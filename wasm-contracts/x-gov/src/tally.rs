use nibiru_std::cw::{Deps, DepsMut, Env, StdError, StdResult};

use nibiru_std::cw_schema::cw_serde;

use crate::{error::ContractError, msg::TallyResult};

/// The final result of a proposal's vote.
#[cw_serde]
pub struct TallyOutcome {
    pub passes: bool,
    pub burn_deposits: bool,
    pub result: TallyResult,
}

/// Counts and deletes one page of votes. Returns None while votes remain, so
/// that each call has bounded gas. No transaction runs between pages.
pub fn step(
    _deps: DepsMut,
    _env: &Env,
    _proposal_id: u64,
) -> Result<Option<TallyOutcome>, ContractError> {
    Err(StdError::generic_err("tally is not implemented").into())
}

/// The tally so far, for queries. Changes no state.
pub fn current(
    _deps: Deps,
    _env: &Env,
    _proposal_id: u64,
) -> StdResult<TallyResult> {
    Err(StdError::generic_err("tally is not implemented"))
}
