//! Stake-weighted tally of a proposal's votes.
//!
//! Each call to [`tally_page`] counts a bounded number of voters and saves its
//! progress. Stake must not move during a tally, so the host runs all pages of
//! a proposal back to back in one EndBlock, each with its own gas limit. A
//! tally resumed at another height starts over.

use std::collections::BTreeMap;

use bech32::{FromBase32, ToBase32, Variant};
use nibiru_std::cw::{
    Addr, Decimal256, Order, QuerierWrapper, StdError, StdResult, Storage,
    Uint256, Uint512,
};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Bound, Map};

#[cw_serde]
#[derive(Copy)]
pub enum VoteOption {
    Yes,
    Abstain,
    No,
    NoWithVeto,
}

#[cw_serde]
pub struct WeightedVoteOption {
    pub option: VoteOption,
    /// The voter's own text, returned unchanged by queries.
    pub weight: String,
}

#[cw_serde]
pub struct Vote {
    pub options: Vec<WeightedVoteOption>,
    pub metadata: String,
}

/// Votes by proposal and voter. A new vote replaces the old one.
pub const VOTES: Map<(u64, &Addr), Vote> = Map::new("votes");

const TALLIES: Map<u64, Tally> = Map::new("tallies");

#[cw_serde]
pub struct TallyParams {
    pub quorum: Decimal256,
    pub threshold: Decimal256,
    pub veto_threshold: Decimal256,
    pub burn_vote_quorum: bool,
    pub burn_vote_veto: bool,
}

/// Voting power per option, in whole tokens.
#[cw_serde]
#[derive(Default)]
pub struct TallyResult {
    pub yes_count: Uint256,
    pub abstain_count: Uint256,
    pub no_count: Uint256,
    pub no_with_veto_count: Uint256,
}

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
}

/// Counts up to `limit` more voters of a proposal. Returns the outcome after
/// the last one, and `None` while voters remain.
pub fn tally_page(
    storage: &mut dyn Storage,
    querier: &QuerierWrapper,
    staking: &Addr,
    height: u64,
    proposal_id: u64,
    params: &TallyParams,
    limit: usize,
) -> StdResult<Option<TallyOutcome>> {
    let mut tally = match TALLIES.may_load(storage, proposal_id)? {
        Some(tally) if tally.height == height => tally,
        _ => Tally::start(querier, staking, height)?,
    };
    if tally.count(storage, querier, staking, proposal_id, limit)? {
        TALLIES.remove(storage, proposal_id);
        return tally.finish(params).map(Some);
    }
    TALLIES.save(storage, proposal_id, &tally)?;
    Ok(None)
}

/// Runs a whole tally without saving anything, for queries.
pub fn tally_now(
    storage: &dyn Storage,
    querier: &QuerierWrapper,
    staking: &Addr,
    proposal_id: u64,
    params: &TallyParams,
    page: usize,
) -> StdResult<TallyOutcome> {
    let mut tally = Tally::start(querier, staking, 0)?;
    while !tally.count(storage, querier, staking, proposal_id, page)? {}
    tally.finish(params)
}

/// Deletes up to `limit` votes of a decided proposal. Returns whether all of
/// them are gone.
pub fn purge_votes(
    storage: &mut dyn Storage,
    proposal_id: u64,
    limit: usize,
) -> bool {
    let votes = VOTES.prefix(proposal_id);
    votes.clear(storage, Some(limit));
    let done = votes
        .keys_raw(storage, None, None, Order::Ascending)
        .next()
        .is_none();
    done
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
        })
    }

    /// Counts one page of voters. Returns whether it was the last page.
    fn count(
        &mut self,
        storage: &dyn Storage,
        querier: &QuerierWrapper,
        staking: &Addr,
        proposal_id: u64,
        limit: usize,
    ) -> StdResult<bool> {
        if limit == 0 {
            return Err(StdError::generic_err("tally page limit is zero"));
        }
        let mut page = VOTES
            .prefix(proposal_id)
            .range(
                storage,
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
        let response: TallyDelegationsResponse = querier.query_wasm_smart(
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
                self.validators[i].vote = vote.options;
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
            let part = mul(power, parse_weight(weight)?)?;
            let result = &mut self.results[*option as usize];
            *result = result.checked_add(part)?;
        }
        self.total = self.total.checked_add(power)?;
        Ok(())
    }

    fn finish(mut self, params: &TallyParams) -> StdResult<TallyOutcome> {
        for validator in std::mem::take(&mut self.validators) {
            if validator.vote.is_empty() {
                continue;
            }
            let undecided = validator.shares.checked_sub(validator.deductions)?;
            self.add(validator.power(undecided)?, &validator.vote)?;
        }

        let [yes, abstain, no, veto] = self.results;
        let outcome = |passes, burn_deposits| {
            Ok(TallyOutcome {
                passes,
                burn_deposits,
                result: TallyResult {
                    yes_count: yes.to_uint_floor(),
                    abstain_count: abstain.to_uint_floor(),
                    no_count: no.to_uint_floor(),
                    no_with_veto_count: veto.to_uint_floor(),
                },
            })
        };
        if self.bonded_tokens.is_zero() {
            return outcome(false, false);
        }
        let bonded = Decimal256::from_atomics(self.bonded_tokens, 0)
            .map_err(|e| StdError::generic_err(e.to_string()))?;
        if quo(self.total, bonded)? < params.quorum {
            return outcome(false, params.burn_vote_quorum);
        }
        if self.total == abstain {
            return outcome(false, false);
        }
        if quo(veto, self.total)? > params.veto_threshold {
            return outcome(false, params.burn_vote_veto);
        }
        let decided = self.total.checked_sub(abstain)?;
        outcome(quo(yes, decided)? > params.threshold, false)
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
    let bytes = Vec::<u8>::from_base32(&data).map_err(invalid)?;
    bech32::encode("nibi", bytes.to_base32(), Variant::Bech32)
        .map(Addr::unchecked)
        .map_err(invalid)
}

/// Reads a weight as the SDK does, which also accepts `+0.5` and `.5`.
pub fn parse_weight(text: &str) -> StdResult<Decimal256> {
    let digits = text.strip_prefix('+').unwrap_or(text);
    if digits.starts_with('.') {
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
