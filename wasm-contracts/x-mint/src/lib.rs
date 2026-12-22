mod decimal;

use decimal::LegacyDec;
use nibiru_std::cw::{
    to_json_binary, Binary, Deps, DepsMut, Env, MessageInfo, Response, StdError,
    StdResult, Uint64,
};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};
use nibiru_std::cw_state::Item;

const STATE: Item<State> = Item::new("state");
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
pub struct ParamsUpdate {
    pub polynomial_factors: Option<Vec<String>>,
    pub inflation_distribution: Option<Distribution>,
    pub epochs_per_period: Option<Uint64>,
    pub periods_per_year: Option<Uint64>,
    pub max_period: Option<Uint64>,
}

#[cw_serde]
pub enum SudoMsg {
    EditParams(ParamsUpdate),
    ToggleInflation {
        enabled: bool,
    },
    CompleteEpoch {
        epoch_identifier: String,
        epoch_number: Uint64,
        allocation_succeeded: bool,
    },
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(State)]
    State {},
    #[returns(String)]
    EpochMintProvision {},
    #[returns(EpochPlan)]
    PlanEpoch { epoch_identifier: String },
}

#[cw_serde]
pub enum EpochPlan {
    Ignore,
    CountSkipped,
    NoProvision,
    Allocate {
        provision: String,
        amount: String,
        staking_rewards: String,
        community_pool: String,
    },
}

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
    fn plan(&self, epoch_identifier: &str) -> StdResult<EpochPlan> {
        if epoch_identifier != DAY {
            return Ok(EpochPlan::Ignore);
        }
        if !self.params.inflation_enabled {
            return Ok(EpochPlan::CountSkipped);
        }
        let provision = self.params.provision(self.period)?;
        if provision <= LegacyDec::ZERO {
            return Ok(EpochPlan::NoProvision);
        }

        let amount = provision.trunc();
        let minted = LegacyDec::parse(&amount)?;
        let distribution = &self.params.inflation_distribution;
        let staking =
            minted.mul(LegacyDec::parse(&distribution.staking_rewards)?)?;
        let community =
            minted.mul(LegacyDec::parse(&distribution.community_pool)?)?;
        Ok(EpochPlan::Allocate {
            provision: provision.format(),
            amount,
            staking_rewards: staking.trunc(),
            community_pool: community.trunc(),
        })
    }

    fn complete(
        &mut self,
        identifier: &str,
        epoch: Uint64,
        allocated: bool,
    ) -> StdResult<Response> {
        match self.plan(identifier)? {
            EpochPlan::CountSkipped => {
                self.skipped_epochs = if self.params.has_inflation_started {
                    self.skipped_epochs.u64().wrapping_add(1).into()
                } else {
                    epoch
                };
            }
            EpochPlan::Allocate {
                provision, amount, ..
            } if allocated => {
                // The Go hook uses uint64 products and signed wrapped subtraction.
                let epochs_per_period = self.params.epochs_per_period.u64();
                let elapsed = (epoch.u64() as i64)
                    .wrapping_sub(
                        epochs_per_period.wrapping_mul(self.period.u64()) as i64,
                    )
                    .wrapping_sub(self.skipped_epochs.u64() as i64);
                if elapsed >= epochs_per_period as i64 {
                    self.period = self.period.u64().wrapping_add(1).into();
                }
                // The Go adapter emits the legacy SDK event with these values.
                return Ok(Response::new().set_data(to_json_binary(
                    &CompletedEpoch {
                        epoch_number: epoch
                            .u64()
                            .wrapping_sub(self.skipped_epochs.u64())
                            .into(),
                        provision,
                        amount,
                    },
                )?));
            }
            _ => {}
        }
        Ok(Response::new())
    }
}

#[cw_serde]
pub struct CompletedEpoch {
    pub epoch_number: Uint64,
    pub provision: String,
    pub amount: String,
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _: Env,
    _: MessageInfo,
    state: State,
) -> StdResult<Response> {
    state.params.validate()?;
    STATE.save(deps.storage, &state)?;
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(deps: Deps, _: Env, msg: QueryMsg) -> StdResult<Binary> {
    let state = STATE.load(deps.storage)?;
    match msg {
        QueryMsg::State {} => to_json_binary(&state),
        QueryMsg::EpochMintProvision {} => {
            to_json_binary(&state.params.provision(state.period)?.format())
        }
        QueryMsg::PlanEpoch { epoch_identifier } => {
            to_json_binary(&state.plan(&epoch_identifier)?)
        }
    }
}

// The host authenticates legacy param edits against x/sudo. After reading the
// plan it invokes the existing native allocation, then reports its result.
#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(deps: DepsMut, _: Env, msg: SudoMsg) -> StdResult<Response> {
    let mut state = STATE.load(deps.storage)?;
    let response = match msg {
        SudoMsg::EditParams(change) => {
            state.params.edit(change)?;
            Response::new()
        }
        SudoMsg::ToggleInflation { enabled } => {
            state.params.inflation_enabled = enabled;
            state.params.has_inflation_started |= enabled;
            Response::new()
        }
        SudoMsg::CompleteEpoch {
            epoch_identifier,
            epoch_number,
            allocation_succeeded,
        } => state.complete(
            &epoch_identifier,
            epoch_number,
            allocation_succeeded,
        )?,
    };
    STATE.save(deps.storage, &state)?;
    Ok(response)
}

#[cfg(test)]
mod tests;
