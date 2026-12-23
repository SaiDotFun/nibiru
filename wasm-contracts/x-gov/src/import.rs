//! Import of the Go gov module's store at the activation height.
//!
//! The host reads the store in key order and passes its raw records in pages,
//! then sends `Finish`. Live proposals keep their IDs, deadlines, deposits and
//! votes, so a vote that is open during the upgrade ends as it would have.
//! Any record that is unknown, out of order or inconsistent stops the import.

use std::fmt::Display;

use nibiru_std::cw::{
    ensure, Addr, Binary, Coin, Coins, DepsMut, Empty, Order, Response,
    StdError, StdResult, Storage, Timestamp,
};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Item, Map};
use nibiru_std::proto::cosmos::{
    base::v1beta1::Coin as ProtoCoin, gov::v1 as proto,
};
use prost::Message;

use crate::{
    error::ContractError,
    msg::{
        AnyMsg, HostMsg, Params, Proposal, ProposalStatus, TallyResult,
        VoteOption, WeightedVoteOption,
    },
    state::{
        save_messages, Vote, ACTIVE_QUEUE, DEPOSITS, GOV_ACCOUNT, INACTIVE_QUEUE,
        NEXT_PROPOSAL_ID, PARAMS, PROPOSALS, VOTES,
    },
    tally::{account, parse_dec},
};

#[cw_serde]
pub enum ImportMsg {
    /// The next (key, value) records of the Go store, in key order.
    Records { records: Vec<(Binary, Binary)> },
    /// Checks the whole import and closes it for good.
    Finish {},
}

const PROGRESS: Item<Progress> = Item::new("import");

#[cw_serde]
#[derive(Default)]
struct Progress {
    last_key: Binary,
    finished: bool,
    last_proposal_id: u64,
    /// Proposals in their deposit or voting period, and their queue entries.
    live: u64,
    queued: u64,
    /// Proposals in their voting period, and their index entries.
    voting: u64,
    indexed: u64,
    has_next_id: bool,
    has_params: bool,
}

pub fn import(
    deps: DepsMut,
    msg: ImportMsg,
) -> Result<Response<HostMsg>, ContractError> {
    let mut progress = match PROGRESS.may_load(deps.storage)? {
        Some(progress) => progress,
        None => {
            ensure!(
                PROPOSALS.is_empty(deps.storage),
                invalid("contract already has proposals")
            );
            Progress::default()
        }
    };
    ensure!(!progress.finished, invalid("already finished"));

    match msg {
        ImportMsg::Records { records } => {
            for (key, value) in records {
                ensure!(key > progress.last_key, invalid("keys out of order"));
                progress.record(deps.storage, &key, &value).map_err(|err| {
                    StdError::generic_err(format!("gov record {key}: {err}"))
                })?;
                progress.last_key = key;
            }
        }
        ImportMsg::Finish {} => progress.finish(deps.as_ref())?,
    }
    PROGRESS.save(deps.storage, &progress)?;
    Ok(Response::new())
}

impl Progress {
    fn record(
        &mut self,
        storage: &mut dyn Storage,
        key: &[u8],
        value: &[u8],
    ) -> StdResult<()> {
        let Some((prefix, key)) = key.split_first() else {
            return Err(invalid("empty key"));
        };
        match prefix {
            0x00 => self.proposal(storage, be_u64(key)?, value),
            0x01 => {
                self.queue(storage, key, value, ProposalStatus::VotingPeriod)
            }
            0x02 => {
                self.queue(storage, key, value, ProposalStatus::DepositPeriod)
            }
            0x03 if key.is_empty() => {
                let next = be_u64(value)?;
                if next <= self.last_proposal_id {
                    return Err(invalid("next proposal ID is taken"));
                }
                self.has_next_id = true;
                NEXT_PROPOSAL_ID.save(storage, &next)
            }
            0x04 => {
                expect_status(
                    storage,
                    be_u64(key)?,
                    &[ProposalStatus::VotingPeriod],
                )?;
                self.indexed += 1;
                Ok(())
            }
            0x10 => {
                let (id, depositor) = split_account(key)?;
                let record: proto::Deposit = decode(value)?;
                if record.proposal_id != id || record.depositor != depositor {
                    return Err(invalid("deposit does not match its key"));
                }
                expect_status(
                    storage,
                    id,
                    &[
                        ProposalStatus::DepositPeriod,
                        ProposalStatus::VotingPeriod,
                    ],
                )?;
                DEPOSITS.save(storage, (id, &depositor), &coins(record.amount)?)
            }
            0x20 => {
                let (id, voter) = split_account(key)?;
                let record: proto::Vote = decode(value)?;
                if record.proposal_id != id || record.voter != voter {
                    return Err(invalid("vote does not match its key"));
                }
                expect_status(storage, id, &[ProposalStatus::VotingPeriod])?;
                let vote = Vote {
                    options: record
                        .options
                        .into_iter()
                        .map(vote_option)
                        .collect::<StdResult<_>>()?,
                    metadata: record.metadata,
                };
                VOTES.save(storage, (id, &voter), &vote)
            }
            0x30 if key.is_empty() => {
                let params = params(decode(value)?)?;
                params.validate().map_err(invalid)?;
                self.has_params = true;
                PARAMS.save(storage, &params)
            }
            _ => Err(invalid("unknown key")),
        }
    }

    fn proposal(
        &mut self,
        storage: &mut dyn Storage,
        id: u64,
        value: &[u8],
    ) -> StdResult<()> {
        let record: proto::Proposal = decode(value)?;
        if record.id != id {
            return Err(invalid("proposal does not match its key"));
        }
        let status = match record.status {
            1 => ProposalStatus::DepositPeriod,
            2 => ProposalStatus::VotingPeriod,
            3 => ProposalStatus::Passed,
            4 => ProposalStatus::Rejected,
            5 => ProposalStatus::Failed,
            _ => return Err(invalid("proposal status")),
        };
        match status {
            ProposalStatus::DepositPeriod => self.live += 1,
            ProposalStatus::VotingPeriod => {
                self.live += 1;
                self.voting += 1;
            }
            _ => {}
        }
        self.last_proposal_id = id;

        let messages = record
            .messages
            .into_iter()
            .map(|any| AnyMsg {
                type_url: any.type_url,
                value: any.value.into(),
            })
            .collect();
        save_messages(storage, id, messages);
        let proposal = Proposal {
            id,
            status,
            final_tally_result: match record.final_tally_result {
                Some(tally) => TallyResult {
                    yes: tally.yes_count.parse()?,
                    abstain: tally.abstain_count.parse()?,
                    no: tally.no_count.parse()?,
                    no_with_veto: tally.no_with_veto_count.parse()?,
                },
                None => TallyResult::default(),
            },
            submit_time: time(record.submit_time)?
                .ok_or_else(|| invalid("no submit time"))?,
            deposit_end_time: time(record.deposit_end_time)?
                .ok_or_else(|| invalid("no deposit end time"))?,
            total_deposit: coins(record.total_deposit)?,
            voting_start_time: time(record.voting_start_time)?,
            voting_end_time: time(record.voting_end_time)?,
            metadata: record.metadata,
            title: record.title,
            summary: record.summary,
            proposer: record.proposer,
        };
        PROPOSALS.save(storage, id, &proposal)
    }

    /// Queue keys hold the deadline as text and then the proposal ID.
    fn queue(
        &mut self,
        storage: &mut dyn Storage,
        key: &[u8],
        value: &[u8],
        status: ProposalStatus,
    ) -> StdResult<()> {
        let id = be_u64(value)?;
        let (deadline, key_id) = key
            .split_at_checked(key.len().saturating_sub(8))
            .ok_or_else(|| invalid("queue key"))?;
        let proposal = expect_status(storage, id, &[status])?;
        let (queue, end): (Map<(u64, u64), Empty>, _) = match status {
            ProposalStatus::VotingPeriod => {
                (ACTIVE_QUEUE, proposal.voting_end_time)
            }
            _ => (INACTIVE_QUEUE, Some(proposal.deposit_end_time)),
        };
        let end = end.ok_or_else(|| invalid("queued without a deadline"))?;
        if be_u64(key_id)? != id || deadline != sortable_time(end).as_bytes() {
            return Err(invalid("queue entry does not match its proposal"));
        }
        self.queued += 1;
        queue.save(storage, (end.nanos(), id), &Empty {})
    }

    fn finish(&mut self, deps: nibiru_std::cw::Deps) -> StdResult<()> {
        if !self.has_next_id || !self.has_params {
            return Err(invalid("no next proposal ID or parameters"));
        }
        // Each entry was matched to a proposal, so equal counts leave none out.
        if self.queued != self.live || self.indexed != self.voting {
            return Err(invalid("a live proposal is missing from its queue"));
        }

        let mut held = Coins::default();
        for queue in [ACTIVE_QUEUE, INACTIVE_QUEUE] {
            for key in queue.keys(deps.storage, None, None, Order::Ascending) {
                let (_, id) = key?;
                let mut total = Coins::default();
                for deposit in DEPOSITS.prefix(id).range(
                    deps.storage,
                    None,
                    None,
                    Order::Ascending,
                ) {
                    for coin in deposit?.1 {
                        total.add(coin.clone())?;
                        held.add(coin)?;
                    }
                }
                let proposal = PROPOSALS.load(deps.storage, id)?;
                if total.into_vec() != proposal.total_deposit {
                    return Err(invalid(format!(
                        "deposits of proposal {id} do not add up"
                    )));
                }
            }
        }
        let account = GOV_ACCOUNT.load(deps.storage)?;
        for coin in held {
            let balance = deps.querier.query_balance(&account, &coin.denom)?;
            if balance.amount < coin.amount {
                return Err(invalid(format!(
                    "gov account holds {balance}, less than its deposits {coin}"
                )));
            }
        }
        self.finished = true;
        Ok(())
    }
}

fn invalid(what: impl Display) -> StdError {
    StdError::generic_err(format!("gov import: {what}"))
}

fn decode<T: Message + Default>(value: &[u8]) -> StdResult<T> {
    T::decode(value).map_err(invalid)
}

fn be_u64(bytes: &[u8]) -> StdResult<u64> {
    let bytes = bytes.try_into().map_err(|_| invalid("expected 8 bytes"))?;
    Ok(u64::from_be_bytes(bytes))
}

/// Splits `ID | address length | address`.
fn split_account(key: &[u8]) -> StdResult<(u64, Addr)> {
    match key.split_at_checked(8) {
        Some((id, [len, address @ ..])) if address.len() == *len as usize => {
            Ok((be_u64(id)?, account(address)?))
        }
        _ => Err(invalid("account key")),
    }
}

fn expect_status(
    storage: &dyn Storage,
    id: u64,
    allowed: &[ProposalStatus],
) -> StdResult<Proposal> {
    let proposal = PROPOSALS.load(storage, id)?;
    if !allowed.contains(&proposal.status) {
        return Err(invalid(format!("proposal {id} has another status")));
    }
    Ok(proposal)
}

fn coins(coins: Vec<ProtoCoin>) -> StdResult<Vec<Coin>> {
    coins
        .into_iter()
        .map(|coin| {
            Ok(Coin::new(
                coin.amount.parse::<u128>().map_err(invalid)?,
                coin.denom,
            ))
        })
        .collect()
}

fn vote_option(
    record: proto::WeightedVoteOption,
) -> StdResult<WeightedVoteOption> {
    let option = match record.option {
        1 => VoteOption::Yes,
        2 => VoteOption::Abstain,
        3 => VoteOption::No,
        4 => VoteOption::NoWithVeto,
        _ => return Err(invalid("vote option")),
    };
    // A bad weight must fail here, not when the vote is tallied.
    parse_dec(&record.weight)?;
    Ok(WeightedVoteOption {
        option,
        weight: record.weight,
    })
}

/// Go's zero time, which old proposals hold for "not yet", reads as none.
fn time(record: Option<prost_types::Timestamp>) -> StdResult<Option<Timestamp>> {
    const GO_ZERO_SECONDS: i64 = -62_135_596_800;
    let Some(time) = record.filter(|time| time.seconds != GO_ZERO_SECONDS)
    else {
        return Ok(None);
    };
    let nanos =
        i128::from(time.seconds) * 1_000_000_000 + i128::from(time.nanos);
    let nanos = u64::try_from(nanos).map_err(invalid)?;
    Ok(Some(Timestamp::from_nanos(nanos)))
}

fn params(record: proto::Params) -> StdResult<Params> {
    let nanos = |period: Option<prost_types::Duration>| {
        let period = period.ok_or_else(|| invalid("missing period"))?;
        let nanos = i128::from(period.seconds) * 1_000_000_000
            + i128::from(period.nanos);
        Ok::<_, StdError>(u64::try_from(nanos).map_err(invalid)?.into())
    };
    Ok(Params {
        min_deposit: coins(record.min_deposit)?,
        max_deposit_period_nanos: nanos(record.max_deposit_period)?,
        voting_period_nanos: nanos(record.voting_period)?,
        quorum: record.quorum,
        threshold: record.threshold,
        veto_threshold: record.veto_threshold,
        min_initial_deposit_ratio: record.min_initial_deposit_ratio,
        burn_vote_quorum: record.burn_vote_quorum,
        burn_proposal_deposit_prevote: record.burn_proposal_deposit_prevote,
        burn_vote_veto: record.burn_vote_veto,
    })
}

/// `sdk.FormatTimeBytes`: UTC as `2006-01-02T15:04:05.000000000`.
fn sortable_time(time: Timestamp) -> String {
    let seconds = time.seconds();
    let (day, second) = (seconds / 86_400, seconds % 86_400);
    // Days to a civil date, with years that start in March.
    let shifted = day + 719_468;
    let (era, day) = (shifted / 146_097, shifted % 146_097);
    let year = (day - day / 1_460 + day / 36_524 - day / 146_096) / 365;
    let day = day - (365 * year + year / 4 - year / 100);
    let month = (5 * day + 2) / 153;
    let day = day - (153 * month + 2) / 5 + 1;
    let month = if month < 10 { month + 3 } else { month - 9 };
    let year = era * 400 + year + u64::from(month <= 2);
    format!(
        "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}.{:09}",
        second / 3_600,
        second / 60 % 60,
        second % 60,
        time.subsec_nanos()
    )
}

#[cfg(test)]
#[path = "import_test.rs"]
mod tests;
