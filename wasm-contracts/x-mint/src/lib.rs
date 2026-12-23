mod decimal;

use bech32::{FromBase32, Variant};
use decimal::LegacyDec;
use nibiru_std::cw::{
    to_json_binary, Binary, CosmosMsg, CustomMsg, CustomQuery, Deps, DepsMut,
    Env, MessageInfo, QueryRequest::Custom, Response, StdError, StdResult,
    Uint256, Uint64,
};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};
use nibiru_std::cw_state::Item;
use nibiru_std::ext_raw::{BankBalances, BankSupply, RawRead};

const INFLATION_ACCOUNT: Item<String> = Item::new("inflation_account");
const DENOM: &str = "unibi";

fn bank_amount(reads: Vec<RawRead<Uint256>>) -> StdResult<Uint256> {
    match reads.as_slice() {
        [RawRead::Value(amount)] => Ok(*amount),
        [RawRead::Missing] => Ok(Uint256::zero()),
        _ => Err(StdError::generic_err("invalid mint bank record")),
    }
}

const ADAPTER: Item<String> = Item::new("adapter");
const STATE: Item<State> = Item::new("state");
const CURSOR: Item<Cursor> = Item::new("cursor");

#[cw_serde]
struct Cursor {
    epoch: Uint64,
    elapsed: u64,
    duration: u64,
    // Keep the first enabled quote until close. Pauses remain immediate.
    terms: Option<Params>,
}

const DAY: &str = "day";

#[cw_serde]
pub struct Params {
    pub polynomial_factors: Vec<String>,
    pub inflation_distribution: Distribution,
    pub inflation_enabled: bool,
    pub has_inflation_started: bool,
    pub epochs_per_period: Uint64,
    pub periods_per_year: Uint64,
    pub max_period: Uint64,
}

#[cw_serde]
pub struct Distribution {
    pub staking_rewards: String,
    pub community_pool: String,
    pub strategic_reserves: String,
}

#[cw_serde]
pub struct State {
    pub params: Params,
    pub period: Uint64,
    pub skipped_epochs: Uint64,
}

#[cw_serde]
pub struct InstantiateMsg {
    pub adapter: String,
    pub inflation_account: String,
    pub state: State,
}

#[cw_serde]
pub struct ParamsUpdate {
    pub polynomial_factors: Option<Vec<String>>,
    pub inflation_distribution: Option<Distribution>,
    pub epochs_per_period: Option<Uint64>,
    pub periods_per_year: Option<Uint64>,
    pub max_period: Option<Uint64>,
}

#[cw_serde]
pub enum ExecuteMsg {
    EditParams(ParamsUpdate),
    ToggleInflation {
        enabled: bool,
    },
    Harvest {
        epoch_number: Uint64,
        elapsed_nanos: Uint64,
        duration_nanos: Uint64,
    },
    AfterEpochEnd {
        epoch_identifier: String,
        epoch_number: Uint64,
    },
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(State)]
    State {},
    #[returns(String)]
    EpochMintProvision {},
    #[returns(String)]
    CirculatingSupply { supply: Option<Uint256> },
    #[returns(String)]
    InflationRate { supply: Option<Uint256> },
}

#[cw_serde]
pub enum HostQuery {
    ChainParams { sender: String },
}
impl CustomQuery for HostQuery {}

#[cw_serde]
pub enum HostMsg {
    MintModule {
        amount: Uint256,
    },
    FundStaking {
        amount: Uint256,
    },
    FundCommunity {
        amount: Uint256,
    },
    FundReserve {
        amount: Uint256,
    },
    InflationEvent {
        epoch_number: Uint64,
        provision: String,
        amount: Uint256,
        staking_rewards: Uint256,
        community_pool: Uint256,
        strategic_reserve: Uint256,
    },
}
impl CustomMsg for HostMsg {}

impl Params {
    fn validate(&self) -> StdResult<()> {
        if self.epochs_per_period.is_zero() || self.periods_per_year.is_zero() {
            return Err(StdError::generic_err(
                "epoch and period counts must be positive",
            ));
        }
        if self.polynomial_factors.is_empty() {
            return Err(StdError::generic_err(
                "polynomial factors cannot be empty",
            ));
        }
        for factor in &self.polynomial_factors {
            LegacyDec::parse(factor)?;
        }
        let distribution = &self.inflation_distribution;
        let ratios = [
            &distribution.staking_rewards,
            &distribution.strategic_reserves,
            &distribution.community_pool,
        ];
        let mut total = LegacyDec::ZERO;
        for ratio in ratios {
            let ratio = LegacyDec::parse(ratio)?;
            if ratio < LegacyDec::ZERO {
                return Err(StdError::generic_err(
                    "distribution ratio must not be negative",
                ));
            }
            total = total.add(ratio)?;
        }
        if total != LegacyDec::integer(1) {
            return Err(StdError::generic_err(
                "distribution ratios must sum to one",
            ));
        }
        Ok(())
    }

    fn provision(&self, period: Uint64) -> StdResult<LegacyDec> {
        if self.epochs_per_period.is_zero()
            || !self.inflation_enabled
            || period >= self.max_period
        {
            return Ok(LegacyDec::ZERO);
        }

        let x = LegacyDec::integer(period.u64() as i64);
        let factors = &self.polynomial_factors;
        let mut value = LegacyDec::ZERO;
        for (index, factor) in factors.iter().enumerate() {
            value = value.add(
                LegacyDec::parse(factor)?
                    .mul(x.pow(factors.len() - index - 1)?)?,
            )?;
        }

        let unibi = value.mul(LegacyDec::integer(1_000_000))?;
        if unibi < LegacyDec::ZERO {
            return Ok(LegacyDec::ZERO);
        }
        unibi.quo(LegacyDec::integer(self.epochs_per_period.u64() as i64))
    }

    fn edit(&mut self, change: ParamsUpdate) -> StdResult<()> {
        if let Some(value) = change.polynomial_factors {
            if value.len() != 6 {
                return Err(StdError::generic_err(
                    "polynomial updates require six factors",
                ));
            }
            self.polynomial_factors = value;
        }
        if let Some(value) = change.inflation_distribution {
            self.inflation_distribution = value;
        }
        if let Some(value) = change.epochs_per_period {
            self.epochs_per_period = value;
        }
        if let Some(value) = change.periods_per_year {
            self.periods_per_year = value;
        }
        if let Some(value) = change.max_period {
            self.max_period = value;
        }
        self.validate()
    }
}

impl State {
    fn inflation_rate(&self, supply: LegacyDec) -> StdResult<LegacyDec> {
        if supply == LegacyDec::ZERO {
            return Ok(LegacyDec::ZERO);
        }
        self.params
            .provision(self.period)?
            .mul(LegacyDec::integer(
                self.params.epochs_per_period.u64() as i64
            ))?
            .mul(LegacyDec::integer(self.params.periods_per_year.u64() as i64))?
            .quo(supply)?
            .mul(LegacyDec::integer(100))
    }

    fn count_day(&mut self, epoch: Uint64, terms: &Params) {
        // The Go hook uses uint64 products and signed wrapped subtraction.
        let epochs_per_period = terms.epochs_per_period.u64();
        let elapsed = (epoch.u64() as i64)
            .wrapping_sub(
                epochs_per_period.wrapping_mul(self.period.u64()) as i64
            )
            .wrapping_sub(self.skipped_epochs.u64() as i64);
        if elapsed >= epochs_per_period as i64 {
            self.period = self.period.u64().wrapping_add(1).into();
        }
    }

    fn after_epoch_end(
        &mut self,
        deps: DepsMut<HostQuery>,
        identifier: &str,
        epoch: Uint64,
    ) -> StdResult<Response<HostMsg>> {
        if identifier != DAY {
            return Ok(Response::new());
        }
        self.settle(deps, epoch, None)
    }

    // Only the day-end callback closes an epoch and advances the schedule.
    // The next call closes a day whose close failed, so the unpaid part of
    // that day is issued late instead of lost.
    fn settle(
        &mut self,
        deps: DepsMut<HostQuery>,
        epoch: Uint64,
        sample: Option<(u64, u64)>,
    ) -> StdResult<Response<HostMsg>> {
        let mut payments = Vec::new();
        let mut day = CURSOR.may_load(deps.storage)?;
        if day.as_ref().is_some_and(|d| d.epoch > epoch) {
            return Err(StdError::generic_err("stale mint epoch"));
        }
        let mut late_closes = 0;
        while let Some(mut d) = day.clone().filter(|d| d.epoch < epoch) {
            if d.elapsed < d.duration {
                if late_closes == MAX_LATE_CLOSES {
                    // Bound the gas of one call. The next call resumes here.
                    CURSOR.save(deps.storage, &d)?;
                    return pay(deps.as_ref(), payments);
                }
                late_closes += 1;
                d = self.advance(&d, d.duration, true, &mut payments)?;
            }
            // A day with no successful call at all is closed as a whole day.
            let next = d.epoch.u64().wrapping_add(1);
            day = (next < epoch.u64()).then(|| Cursor {
                epoch: next.into(),
                elapsed: 0,
                duration: 1,
                terms: None,
            });
        }
        let current = day.unwrap_or(Cursor {
            epoch,
            elapsed: 0,
            duration: sample.map_or(1, |(_, duration)| duration),
            terms: None,
        });
        let end = match sample {
            Some((elapsed, duration)) => {
                if elapsed >= duration
                    || elapsed < current.elapsed
                    || duration != current.duration
                {
                    return Err(StdError::generic_err(
                        "invalid harvest interval",
                    ));
                }
                elapsed
            }
            None => current.duration,
        };
        let current =
            self.advance(&current, end, sample.is_none(), &mut payments)?;
        CURSOR.save(deps.storage, &current)?;
        pay(deps.as_ref(), payments)
    }

    // Moves `day` to `end` and records what that time issues. A close also
    // counts the day toward the period, or as skipped when nothing was due.
    fn advance(
        &mut self,
        day: &Cursor,
        end: u64,
        closing: bool,
        payments: &mut Vec<Payment>,
    ) -> StdResult<Cursor> {
        if day.elapsed == end {
            return Ok(day.clone());
        }
        let enabled = self.params.inflation_enabled;
        let terms = day
            .terms
            .clone()
            .or_else(|| enabled.then(|| self.params.clone()));
        let next = Cursor {
            epoch: day.epoch,
            elapsed: end,
            duration: day.duration,
            terms: if closing { None } else { terms.clone() },
        };
        let Some(terms) = terms else {
            if closing {
                self.skipped_epochs = if self.params.has_inflation_started {
                    self.skipped_epochs.u64().wrapping_add(1).into()
                } else {
                    day.epoch
                };
            }
            return Ok(next);
        };
        let provision = terms.provision(self.period)?;
        if provision <= LegacyDec::ZERO {
            return Ok(next);
        }
        if closing {
            self.count_day(day.epoch, &terms);
        }
        if !enabled {
            return Ok(next);
        }

        let amount = provision.trunc().parse::<Uint256>()?;
        let minted = LegacyDec::parse(&amount.to_string())?;
        let share = |ratio| {
            minted
                .mul(LegacyDec::parse(ratio)?)?
                .trunc()
                .parse::<Uint256>()
        };
        let distribution = &terms.inflation_distribution;
        let staking = share(&distribution.staking_rewards)?;
        let community = share(&distribution.community_pool)?;
        let reserve = amount.checked_sub(staking)?.checked_sub(community)?;
        // Differences of cumulative floors preserve each daily integer allocation.
        // Both endpoints are bounded by the same nonzero duration.
        let (start, duration) = (day.elapsed, day.duration);
        let portion = |daily: Uint256| {
            daily.multiply_ratio(end, duration)
                - daily.multiply_ratio(start, duration)
        };
        payments.push(Payment {
            epoch: day
                .epoch
                .u64()
                .wrapping_sub(self.skipped_epochs.u64())
                .into(),
            provision: provision.format(),
            staking_rewards: portion(staking),
            community_pool: portion(community),
            strategic_reserve: portion(reserve),
        });
        Ok(next)
    }
}

// One day's issuance for the time a call settled.
struct Payment {
    epoch: Uint64,
    provision: String,
    staking_rewards: Uint256,
    community_pool: Uint256,
    strategic_reserve: Uint256,
}

impl Payment {
    fn amount(&self) -> Uint256 {
        self.staking_rewards + self.community_pool + self.strategic_reserve
    }
}

// Days whose close failed that one call may close before the current day.
const MAX_LATE_CLOSES: usize = 7;

// Mints every payment as one set of transfers, then emits one inflation
// event per payment. Every message must succeed for the callback to commit.
fn pay(
    deps: Deps<HostQuery>,
    payments: Vec<Payment>,
) -> StdResult<Response<HostMsg>> {
    let total = |part: fn(&Payment) -> Uint256| {
        payments.iter().map(part).fold(Uint256::zero(), |a, b| a + b)
    };
    let staking_rewards = total(|p| p.staking_rewards);
    let community_pool = total(|p| p.community_pool);
    let strategic_reserve = total(|p| p.strategic_reserve);
    let amount = staking_rewards + community_pool + strategic_reserve;
    let mut response = Response::new();
    let mut sweep = Uint256::zero();
    if !amount.is_zero() {
        // Sweep any prior balance together with the remainder after truncation.
        let account = INFLATION_ACCOUNT.load(deps.storage)?;
        sweep = bank_amount(
            deps.querier
                .query_ext_raw(BankBalances::new(&[account], DENOM))?,
        )?;
        response = response.add_messages(
            [
                HostMsg::MintModule { amount },
                HostMsg::FundStaking {
                    amount: staking_rewards,
                },
                HostMsg::FundCommunity {
                    amount: community_pool,
                },
                HostMsg::FundReserve {
                    amount: strategic_reserve.checked_add(sweep)?,
                },
            ]
            .map(CosmosMsg::Custom),
        );
    }
    for p in payments {
        let amount = p.amount();
        // The first nonzero payment reports the swept balance.
        let swept = if amount.is_zero() {
            Uint256::zero()
        } else {
            std::mem::take(&mut sweep)
        };
        response = response.add_message(CosmosMsg::Custom(
            HostMsg::InflationEvent {
                epoch_number: p.epoch,
                provision: p.provision,
                amount,
                staking_rewards: p.staking_rewards,
                community_pool: p.community_pool,
                strategic_reserve: p.strategic_reserve.checked_add(swept)?,
            },
        ));
    }
    Ok(response)
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut<HostQuery>,
    _: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> StdResult<Response> {
    reject_funds(&info)?;
    validate_address(&msg.adapter)?;
    validate_address(&msg.inflation_account)?;
    if msg.adapter == msg.inflation_account {
        return Err(StdError::generic_err("mint account cannot be the adapter"));
    }
    msg.state.params.validate()?;
    INFLATION_ACCOUNT.save(deps.storage, &msg.inflation_account)?;
    ADAPTER.save(deps.storage, &msg.adapter)?;
    STATE.save(deps.storage, &msg.state)?;
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(deps: Deps<HostQuery>, _: Env, msg: QueryMsg) -> StdResult<Binary> {
    let mut state = STATE.load(deps.storage)?;
    if state.params.inflation_enabled
        && matches!(
            msg,
            QueryMsg::EpochMintProvision {} | QueryMsg::InflationRate { .. }
        )
    {
        if let Some(terms) = CURSOR.may_load(deps.storage)?.and_then(|p| p.terms)
        {
            state.params = terms;
        }
    }
    match msg {
        QueryMsg::State {} => to_json_binary(&state),
        QueryMsg::EpochMintProvision {} => {
            to_json_binary(&state.params.provision(state.period)?.format())
        }
        QueryMsg::CirculatingSupply { supply }
        | QueryMsg::InflationRate { supply } => {
            // Fixed gRPC queries supply the bank snapshot because callbacks are disabled.
            let amount: Uint256 = match supply {
                Some(amount) => amount,
                None => bank_amount(
                    deps.querier.query_ext_raw(BankSupply::new(&[DENOM]))?,
                )?,
            };
            let supply = LegacyDec::parse(&amount.to_string())?;
            if matches!(msg, QueryMsg::InflationRate { .. }) {
                to_json_binary(&state.inflation_rate(supply)?.format())
            } else {
                to_json_binary(&supply.format())
            }
        }
    }
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    mut deps: DepsMut<HostQuery>,
    _: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> StdResult<Response<HostMsg>> {
    reject_funds(&info)?;
    let allowed = match msg {
        ExecuteMsg::Harvest { .. } | ExecuteMsg::AfterEpochEnd { .. } => {
            info.sender.as_str() == ADAPTER.load(deps.storage)?
        }
        ExecuteMsg::EditParams(_) | ExecuteMsg::ToggleInflation { .. } => {
            deps.querier.query(&Custom(HostQuery::ChainParams {
                sender: info.sender.into_string(),
            }))?
        }
    };
    if !allowed {
        return Err(StdError::generic_err("unauthorized mint operation"));
    }
    let mut state = STATE.load(deps.storage)?;
    let response = match msg {
        ExecuteMsg::EditParams(change) => {
            state.params.edit(change)?;
            Response::new()
        }
        ExecuteMsg::ToggleInflation { enabled } => {
            state.params.inflation_enabled = enabled;
            state.params.has_inflation_started |= enabled;
            Response::new()
        }
        ExecuteMsg::Harvest {
            epoch_number,
            elapsed_nanos,
            duration_nanos,
        } => state.settle(
            deps.branch(),
            epoch_number,
            Some((elapsed_nanos.u64(), duration_nanos.u64())),
        )?,
        ExecuteMsg::AfterEpochEnd {
            epoch_identifier,
            epoch_number,
        } => state.after_epoch_end(
            deps.branch(),
            &epoch_identifier,
            epoch_number,
        )?,
    };
    STATE.save(deps.storage, &state)?;
    Ok(response)
}

fn reject_funds(info: &MessageInfo) -> StdResult<()> {
    if !info.funds.is_empty() {
        return Err(StdError::generic_err("mint adapter does not accept funds"));
    }
    Ok(())
}

fn validate_address(address: &str) -> StdResult<()> {
    let invalid = || StdError::generic_err("invalid mint address");
    let (prefix, words, variant) =
        bech32::decode(address).map_err(|_| invalid())?;
    if prefix != "nibi"
        || variant != Variant::Bech32
        || Vec::<u8>::from_base32(&words).map_err(|_| invalid())?.len() != 20
        || address != address.to_ascii_lowercase()
    {
        return Err(invalid());
    }
    Ok(())
}

#[cfg(test)]
mod tests;
