//! Stake-weighted tally of a proposal's votes.
//!
//! Each call to [`step`] handles a bounded number of votes and saves its
//! progress. Stake must not move while votes are counted, so the host repeats
//! the step within one EndBlock, each time with its own gas limit. Counting
//! resumed at another height starts over, which is safe because votes are
//! deleted only after the last one is counted.

use std::collections::BTreeMap;

use bech32::{FromBase32, ToBase32, Variant};
use nibiru_std::cw::{
    Addr, Decimal256, Deps, DepsMut, Env, Order, QuerierWrapper, StdError,
    StdResult, Uint256, Uint512,
};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Bound, Map};

use crate::{
    error::ContractError,
    msg::{Params, TallyResult, WeightedVoteOption},
    state::{PARAMS, STAKING, VOTES},
};

/// Voters counted, or votes deleted, by one step.
const PAGE: usize = 50;

const TALLIES: Map<u64, Tally> = Map::new("tallies");

pub(crate) fn clear(
    storage: &mut dyn nibiru_std::cw::Storage,
    proposal_id: u64,
) {
    TALLIES.remove(storage, proposal_id);
}

/// The final result of a proposal's vote.
#[cw_serde]
pub struct TallyOutcome {
    pub passes: bool,
    pub burn_deposits: bool,
    pub result: TallyResult,
}

/// Queries that the staking contract answers for governance.
#[cw_serde]
pub enum StakingQuery {
    /// Bonded validators, as in `IterateBondedValidatorsByPower`.
    TallyValidators {},
    /// Every delegation of each delegator, in request order.
    TallyDelegations { delegators: Vec<Addr> },
}

#[cw_serde]
pub struct TallyValidatorsResponse {
    /// The bonded pool, as in `TotalBondedTokens`.
    pub bonded_tokens: Uint256,
    pub validators: Vec<TallyValidator>,
}

#[cw_serde]
pub struct TallyValidator {
    pub operator: String,
    pub tokens: Uint256,
    pub shares: Decimal256,
}

#[cw_serde]
pub struct TallyDelegationsResponse {
    /// (operator, shares) pairs, one list per requested delegator.
    pub delegations: Vec<Vec<(String, Decimal256)>>,
}

#[cw_serde]
struct ValidatorTally {
    operator: String,
    account: Addr,
    tokens: Uint256,
    shares: Decimal256,
    /// Shares whose delegators voted for themselves.
    deductions: Decimal256,
    vote: Vec<WeightedVoteOption>,
}

#[cw_serde]
struct Tally {
    height: u64,
    last_voter: Option<Addr>,
    bonded_tokens: Uint256,
    validators: Vec<ValidatorTally>,
    /// Power per option, indexed by `VoteOption`.
    results: [Decimal256; 4],
    total: Decimal256,
    /// Set after the last vote is counted, while votes are being deleted.
    outcome: Option<TallyOutcome>,
}

/// Counts one page of votes, or deletes one page after all are counted.
/// Returns the outcome once no votes are left.
pub fn step(
    deps: DepsMut,
    env: &Env,
    proposal_id: u64,
) -> Result<Option<TallyOutcome>, ContractError> {
    Ok(step_by(deps, env, proposal_id, PAGE)?)
}

/// The tally so far, for queries. Changes no state.
pub fn current(
    deps: Deps,
    env: &Env,
    proposal_id: u64,
) -> StdResult<TallyResult> {
    let staking = STAKING.load(deps.storage)?;
    let mut tally = Tally::start(&deps.querier, &staking, env.block.height)?;
    while !tally.count(deps, &staking, proposal_id, PAGE)? {}
    Ok(tally.finish(&PARAMS.load(deps.storage)?)?.result)
}

fn step_by(
    deps: DepsMut,
    env: &Env,
    proposal_id: u64,
    page: usize,
) -> StdResult<Option<TallyOutcome>> {
    let height = env.block.height;
    let staking = STAKING.load(deps.storage)?;
    let mut tally = match TALLIES.may_load(deps.storage, proposal_id)? {
        Some(t) if t.outcome.is_some() || t.height == height => t,
        _ => Tally::start(&deps.querier, &staking, height)?,
    };

    if tally.outcome.is_none() {
        if tally.count(deps.as_ref(), &staking, proposal_id, page)? {
            let params = PARAMS.load(deps.storage)?;
            tally.outcome = Some(tally.finish(&params)?);
            tally.validators.clear();
        }
        TALLIES.save(deps.storage, proposal_id, &tally)?;
        return Ok(None);
    }

    let votes = VOTES.prefix(proposal_id);
    votes.clear(deps.storage, Some(page));
    if votes
        .keys_raw(deps.storage, None, None, Order::Ascending)
        .next()
        .is_some()
    {
        return Ok(None);
    }
    clear(deps.storage, proposal_id);
    Ok(tally.outcome)
}

impl Tally {
    fn start(
        querier: &QuerierWrapper,
        staking: &Addr,
        height: u64,
    ) -> StdResult<Self> {
        let bonded: TallyValidatorsResponse = querier
            .query_wasm_smart(staking, &StakingQuery::TallyValidators {})?;
        let validators = bonded
            .validators
            .into_iter()
            .map(|validator| {
                Ok(ValidatorTally {
                    account: operator_account(&validator.operator)?,
                    operator: validator.operator,
                    tokens: validator.tokens,
                    shares: validator.shares,
                    deductions: Decimal256::zero(),
                    vote: vec![],
                })
            })
            .collect::<StdResult<_>>()?;
        Ok(Self {
            height,
            last_voter: None,
            bonded_tokens: bonded.bonded_tokens,
            validators,
            results: [Decimal256::zero(); 4],
            total: Decimal256::zero(),
            outcome: None,
        })
    }

    /// Counts one page of voters. Returns whether it was the last page.
    fn count(
        &mut self,
        deps: Deps,
        staking: &Addr,
        proposal_id: u64,
        limit: usize,
    ) -> StdResult<bool> {
        let mut page = VOTES
            .prefix(proposal_id)
            .range(
                deps.storage,
                self.last_voter.as_ref().map(Bound::exclusive),
                None,
                Order::Ascending,
            )
            // One extra vote tells whether another page is needed.
            .take(limit + 1)
            .collect::<StdResult<Vec<_>>>()?;
        let last = page.len() <= limit;
        page.truncate(limit);
        if page.is_empty() {
            return Ok(true);
        }

        let delegators: Vec<Addr> =
            page.iter().map(|(voter, _)| voter.clone()).collect();
        self.last_voter = delegators.last().cloned();
        let response: TallyDelegationsResponse = deps.querier.query_wasm_smart(
            staking,
            &StakingQuery::TallyDelegations { delegators },
        )?;
        if response.delegations.len() != page.len() {
            return Err(StdError::generic_err(
                "staking answered for the wrong number of delegators",
            ));
        }

        let accounts: BTreeMap<Addr, usize> = self
            .validators
            .iter()
            .enumerate()
            .map(|(i, validator)| (validator.account.clone(), i))
            .collect();
        let operators: BTreeMap<String, usize> = self
            .validators
            .iter()
            .enumerate()
            .map(|(i, validator)| (validator.operator.clone(), i))
            .collect();
        for ((voter, vote), delegations) in
            page.into_iter().zip(response.delegations)
        {
            for (operator, shares) in delegations {
                let Some(&i) = operators.get(&operator) else {
                    continue;
                };
                let validator = &mut self.validators[i];
                validator.deductions =
                    validator.deductions.checked_add(shares)?;
                let power = validator.power(shares)?;
                self.add(power, &vote.options)?;
            }
            // A validator's own delegation was counted above, like any other.
            if let Some(&i) = accounts.get(&voter) {
                // Keep the original text in the vote and event. Only the
                // numeric weights need to survive between tally pages.
                let mut options = vote.options;
                for option in &mut options {
                    option.weight = parse_dec(&option.weight)?.to_string();
                }
                self.validators[i].vote = options;
            }
        }
        Ok(last)
    }

    fn add(
        &mut self,
        power: Decimal256,
        options: &[WeightedVoteOption],
    ) -> StdResult<()> {
        for WeightedVoteOption { option, weight } in options {
            let part = mul(power, parse_dec(weight)?)?;
            let result = &mut self.results[*option as usize];
            *result = result.checked_add(part)?;
        }
        self.total = self.total.checked_add(power)?;
        Ok(())
    }

    fn finish(&mut self, params: &Params) -> StdResult<TallyOutcome> {
        for i in 0..self.validators.len() {
            let validator = &self.validators[i];
            if validator.vote.is_empty() {
                continue;
            }
            let vote = validator.vote.clone();
            let undecided =
                validator.shares.checked_sub(validator.deductions)?;
            self.add(validator.power(undecided)?, &vote)?;
        }

        let [yes, abstain, no, veto] = self.results;
        let outcome = |passes, burn_deposits| {
            Ok(TallyOutcome {
                passes,
                burn_deposits,
                result: TallyResult {
                    yes: yes.to_uint_floor(),
                    abstain: abstain.to_uint_floor(),
                    no: no.to_uint_floor(),
                    no_with_veto: veto.to_uint_floor(),
                },
            })
        };
        if self.bonded_tokens.is_zero() {
            return outcome(false, false);
        }
        let bonded = Decimal256::from_atomics(self.bonded_tokens, 0)
            .map_err(|e| StdError::generic_err(e.to_string()))?;
        if quo(self.total, bonded)? < parse_dec(&params.quorum)? {
            return outcome(false, params.burn_vote_quorum);
        }
        if self.total == abstain {
            return outcome(false, false);
        }
        if quo(veto, self.total)? > parse_dec(&params.veto_threshold)? {
            return outcome(false, params.burn_vote_veto);
        }
        let decided = self.total.checked_sub(abstain)?;
        outcome(quo(yes, decided)? > parse_dec(&params.threshold)?, false)
    }
}

impl ValidatorTally {
    /// Tokens behind a number of this validator's shares.
    fn power(&self, shares: Decimal256) -> StdResult<Decimal256> {
        let scaled = shares.atomics().checked_mul(self.tokens)?;
        quo(Decimal256::new(scaled), self.shares)
    }
}

/// The account that shares its bytes with a validator operator address.
fn operator_account(operator: &str) -> StdResult<Addr> {
    let invalid = |_| StdError::generic_err("invalid validator operator");
    let (_, data, _) = bech32::decode(operator).map_err(invalid)?;
    account(&Vec::<u8>::from_base32(&data).map_err(invalid)?)
}

fn account(bytes: &[u8]) -> StdResult<Addr> {
    bech32::encode("nibi", bytes.to_base32(), Variant::Bech32)
        .map(Addr::unchecked)
        .map_err(|_| StdError::generic_err("invalid account"))
}

/// LegacyDec removes a leading minus before parsing a signed integer,
/// then negates the result. Two minus signs therefore give a positive weight.
pub(crate) fn parse_dec(text: &str) -> StdResult<Decimal256> {
    let unsigned = text.strip_prefix('+').or_else(|| text.strip_prefix("--"));
    let digits = unsigned.unwrap_or(text);
    if !digits.bytes().all(|b| b.is_ascii_digit() || b == b'.') {
        return Err(StdError::generic_err("invalid decimal"));
    }
    if unsigned.is_some() && digits.starts_with('.') {
        return format!("0{digits}").parse();
    }
    digits.parse()
}

// SDK decimals round half to even at 18 places. Decimal256 truncates.
const SCALE: u128 = 1_000_000_000_000_000_000;

fn mul(a: Decimal256, b: Decimal256) -> StdResult<Decimal256> {
    round(a.atomics().full_mul(b.atomics()))
}

fn quo(a: Decimal256, b: Decimal256) -> StdResult<Decimal256> {
    // The SDK truncates to 36 places before it rounds to 18.
    let scaled = a.atomics().full_mul(Uint256::from(SCALE * SCALE));
    round(scaled.checked_div(b.atomics().into())?)
}

fn round(value: Uint512) -> StdResult<Decimal256> {
    let scale = Uint512::from(SCALE);
    let half = Uint512::from(SCALE / 2);
    let (whole, rest) = (value / scale, value % scale);
    let odd = whole % Uint512::from(2u8) == Uint512::from(1u8);
    let up = rest > half || (rest == half && odd);
    let rounded = whole + Uint512::from(up as u8);
    Ok(Decimal256::new(rounded.try_into()?))
}

#[cfg(test)]
#[path = "tally_test.rs"]
mod tests;
