use std::str::FromStr;

use nibiru_std::cw::{
    to_json_binary, Addr, BankMsg, Binary, Coin, Coins, Decimal256, Deps,
    DepsMut, Empty, Env, Event, MessageInfo, Order, Reply, Response, StdError,
    StdResult, Storage, SubMsg, Timestamp,
};
use nibiru_std::cw_state::Bound;

use crate::{
    error::ContractError,
    import,
    msg::{
        AnyMsg, DepositResponse, EndBlockResponse, ExecuteMsg, HostMsg,
        InstantiateMsg, Proposal, ProposalResponse, ProposalStatus,
        ProposalsResponse, QueryMsg, SubmitProposalResponse, SudoMsg,
        TallyResult, VoteOption, VoteResponse, WeightedVoteOption,
    },
    params::format_coins,
    state::{
        delete_messages, first_due, load_messages, save_messages, Closing,
        Config, Outcome, Phase, Vote, ACTIVE_QUEUE, CLOSING, CONFIG, DEPOSITS,
        INACTIVE_QUEUE, NEXT_PROPOSAL_ID, PARAMS, PROPOSALS, VOTES,
    },
    tally::{self, TallyOutcome},
};

const EXECUTE_REPLY_ID: u64 = 1;
/// Deposits returned or burned by one `EndBlock` call.
pub(crate) const DEPOSITS_PER_STEP: usize = 50;
const DEFAULT_LIMIT: u32 = 30;
const MAX_LIMIT: u32 = 100;
/// Proposals that one `Proposals` query may read while filtering.
pub(crate) const MAX_SCAN: usize = 200;

type ContractResult = Result<Response<HostMsg>, ContractError>;

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _env: Env,
    info: MessageInfo,
    msg: InstantiateMsg,
) -> ContractResult {
    reject_funds(&info)?;
    msg.params.validate()?;
    PARAMS.save(deps.storage, &msg.params)?;
    NEXT_PROPOSAL_ID.save(deps.storage, &msg.next_proposal_id)?;
    CONFIG.save(
        deps.storage,
        &Config {
            gov_account: deps.api.addr_validate(&msg.gov_account)?,
            staking: deps.api.addr_validate(&msg.staking)?,
            max_metadata_len: msg.max_metadata_len,
            execution_gas_limit: msg.execution_gas_limit,
        },
    )?;
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> ContractResult {
    match msg {
        ExecuteMsg::SubmitProposal {
            messages,
            metadata,
            title,
            summary,
        } => {
            submit_proposal(deps, env, info, messages, metadata, title, summary)
        }
        ExecuteMsg::Deposit { proposal_id } => {
            let (response, voting_started) = add_deposit(
                deps.storage,
                env.block.time,
                proposal_id,
                info,
                Response::new(),
            )?;
            Ok(if voting_started {
                response.add_event(voting_started_event(
                    "proposal_deposit",
                    proposal_id,
                ))
            } else {
                response
            })
        }
        ExecuteMsg::Vote {
            proposal_id,
            options,
            metadata,
        } => vote(deps.storage, info, proposal_id, options, metadata),
        ExecuteMsg::UpdateParams { params } => {
            reject_funds(&info)?;
            if info.sender != CONFIG.load(deps.storage)?.gov_account {
                return Err(ContractError::InvalidSigner(info.sender.into()));
            }
            params.validate()?;
            PARAMS.save(deps.storage, &params)?;
            Ok(Response::new())
        }
    }
}

fn submit_proposal(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    messages: Vec<AnyMsg>,
    metadata: String,
    title: String,
    summary: String,
) -> ContractResult {
    if title.is_empty() {
        return Err(ContractError::EmptyField("title"));
    }
    if summary.is_empty() {
        return Err(ContractError::EmptyField("summary"));
    }
    if messages.is_empty() && metadata.is_empty() {
        return Err(ContractError::NoProposalMsgs);
    }
    let params = PARAMS.load(deps.storage)?;
    params.check_initial_deposit(&info.funds)?;
    let config = CONFIG.load(deps.storage)?;
    for text in [&metadata, &summary, &title] {
        check_length(&config, text)?;
    }

    let id = NEXT_PROPOSAL_ID.load(deps.storage)?;
    NEXT_PROPOSAL_ID.save(deps.storage, &(id + 1))?;
    let now = env.block.time;
    let proposal = Proposal {
        id,
        status: ProposalStatus::DepositPeriod,
        final_tally_result: TallyResult::default(),
        submit_time: now,
        deposit_end_time: now.plus_nanos(params.max_deposit_period_ns.u64()),
        total_deposit: vec![],
        voting_start_time: None,
        voting_end_time: None,
        metadata,
        title,
        summary,
        proposer: info.sender.to_string(),
    };
    PROPOSALS.save(deps.storage, id, &proposal)?;
    INACTIVE_QUEUE.save(
        deps.storage,
        (proposal.deposit_end_time.nanos(), id),
        &Empty {},
    )?;

    let mut submitted = Event::new("submit_proposal")
        .add_attribute("proposal_id", id.to_string());
    if !messages.is_empty() {
        let urls: String = messages
            .iter()
            .map(|msg| format!(",{}", msg.type_url))
            .collect();
        submitted = submitted.add_attribute("proposal_messages", urls);
    }
    save_messages(deps.storage, id, messages);

    let response = Response::new()
        .set_data(to_json_binary(&SubmitProposalResponse { proposal_id: id })?)
        .add_message(HostMsg::CheckProposal { proposal_id: id })
        .add_event(submitted);
    let (response, voting_started) =
        add_deposit(deps.storage, now, id, info, response)?;
    Ok(if voting_started {
        response.add_event(voting_started_event("submit_proposal", id))
    } else {
        response
    })
}

/// Records the attached funds as a deposit and forwards them to the gov
/// account. Starts the voting period once the total reaches the minimum.
fn add_deposit(
    storage: &mut dyn Storage,
    now: Timestamp,
    proposal_id: u64,
    info: MessageInfo,
    mut response: Response<HostMsg>,
) -> Result<(Response<HostMsg>, bool), ContractError> {
    let mut proposal = PROPOSALS
        .may_load(storage, proposal_id)?
        .ok_or(ContractError::UnknownProposal(proposal_id))?;
    if !matches!(
        proposal.status,
        ProposalStatus::DepositPeriod | ProposalStatus::VotingPeriod
    ) || is_closing(storage, proposal_id)?
    {
        return Err(ContractError::InactiveProposal(proposal_id));
    }
    let params = PARAMS.load(storage)?;
    params.check_deposit_denoms(&info.funds)?;

    proposal.total_deposit = add_coins(proposal.total_deposit, &info.funds)?;
    let voting_started = proposal.status == ProposalStatus::DepositPeriod
        && params.min_deposit_reached(&proposal.total_deposit);
    if voting_started {
        let end = now.plus_nanos(params.voting_period_ns.u64());
        proposal.status = ProposalStatus::VotingPeriod;
        proposal.voting_start_time = Some(now);
        proposal.voting_end_time = Some(end);
        INACTIVE_QUEUE
            .remove(storage, (proposal.deposit_end_time.nanos(), proposal_id));
        ACTIVE_QUEUE.save(storage, (end.nanos(), proposal_id), &Empty {})?;
    }
    PROPOSALS.save(storage, proposal_id, &proposal)?;

    let key = (proposal_id, &info.sender);
    let earlier = DEPOSITS.may_load(storage, key)?.unwrap_or_default();
    DEPOSITS.save(storage, key, &add_coins(earlier, &info.funds)?)?;

    // Wasm events cannot carry an empty value.
    let mut event = Event::new("proposal_deposit");
    if !info.funds.is_empty() {
        event = event.add_attribute("amount", format_coins(&info.funds));
        response = response.add_message(BankMsg::Send {
            to_address: CONFIG.load(storage)?.gov_account.into(),
            amount: info.funds,
        });
    }
    event = event.add_attribute("proposal_id", proposal_id.to_string());
    Ok((response.add_event(event), voting_started))
}

fn vote(
    storage: &mut dyn Storage,
    info: MessageInfo,
    proposal_id: u64,
    options: Vec<WeightedVoteOption>,
    metadata: String,
) -> ContractResult {
    reject_funds(&info)?;
    let in_voting_period = PROPOSALS
        .may_load(storage, proposal_id)?
        .is_some_and(|p| p.status == ProposalStatus::VotingPeriod);
    if !in_voting_period || is_closing(storage, proposal_id)? {
        return Err(ContractError::InactiveProposal(proposal_id));
    }
    check_length(&CONFIG.load(storage)?, &metadata)?;
    check_vote_options(&options)?;

    let event = Event::new("proposal_vote")
        .add_attribute("voter", &info.sender)
        .add_attribute("option", format_vote_options(&options))
        .add_attribute("proposal_id", proposal_id.to_string());
    VOTES.save(
        storage,
        (proposal_id, &info.sender),
        &Vote { options, metadata },
    )?;
    Ok(Response::new().add_event(event))
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(deps: DepsMut, env: Env, msg: SudoMsg) -> ContractResult {
    match msg {
        SudoMsg::EndBlock {} => end_block(deps, env, tally::step),
        SudoMsg::Import(msg) => import::import(deps, msg),
    }
}

/// Moves the earliest expired proposal one phase forward: tally, then
/// deposits, then execution. Proposals below the minimum deposit go first.
pub(crate) fn end_block(
    deps: DepsMut,
    env: Env,
    tally: impl Fn(DepsMut, &Env, u64) -> Result<Option<TallyOutcome>, ContractError>,
) -> ContractResult {
    let now = env.block.time.nanos();
    let closing = if let Some(closing) = CLOSING.may_load(deps.storage)? {
        closing
    } else if let Some(proposal_id) =
        first_due(deps.storage, &INACTIVE_QUEUE, now)?
    {
        let burn = PARAMS.load(deps.storage)?.burn_proposal_deposit_prevote;
        Closing {
            proposal_id,
            phase: Phase::Deposits {
                burn,
                outcome: Outcome::Dropped,
            },
        }
    } else if let Some(proposal_id) =
        first_due(deps.storage, &ACTIVE_QUEUE, now)?
    {
        Closing {
            proposal_id,
            phase: Phase::Tally,
        }
    } else {
        return Ok(Response::new()
            .set_data(to_json_binary(&EndBlockResponse { done: true })?));
    };
    CLOSING.save(deps.storage, &closing)?;

    let id = closing.proposal_id;
    let response = match closing.phase {
        Phase::Tally => {
            let storage = deps.storage;
            let page = DepsMut {
                storage,
                api: deps.api,
                querier: deps.querier,
            };
            if let Some(outcome) = tally(page, &env, id)? {
                let mut proposal = PROPOSALS.load(storage, id)?;
                proposal.final_tally_result = outcome.result;
                PROPOSALS.save(storage, id, &proposal)?;
                let phase = Phase::Deposits {
                    burn: outcome.burn_deposits,
                    outcome: if outcome.passes {
                        Outcome::Passed
                    } else {
                        Outcome::Rejected
                    },
                };
                CLOSING.save(
                    storage,
                    &Closing {
                        proposal_id: id,
                        phase,
                    },
                )?;
            }
            Response::new()
        }
        Phase::Deposits { burn, outcome } => {
            settle_deposits(deps.storage, id, burn, outcome)?
        }
        Phase::Execute => Response::new().add_submessage(
            SubMsg::reply_always(
                HostMsg::ExecuteProposal { proposal_id: id },
                EXECUTE_REPLY_ID,
            )
            .with_gas_limit(CONFIG.load(deps.storage)?.execution_gas_limit),
        ),
    };
    Ok(response.set_data(to_json_binary(&EndBlockResponse { done: false })?))
}

/// Refunds or burns one page of deposits. The last page decides what follows.
fn settle_deposits(
    storage: &mut dyn Storage,
    proposal_id: u64,
    burn: bool,
    outcome: Outcome,
) -> ContractResult {
    let mut page = DEPOSITS
        .prefix(proposal_id)
        .range(storage, None, None, Order::Ascending)
        .take(DEPOSITS_PER_STEP + 1)
        .collect::<StdResult<Vec<_>>>()?;
    let last_page = page.len() <= DEPOSITS_PER_STEP;
    page.truncate(DEPOSITS_PER_STEP);

    let mut response = Response::new();
    let gov_account = CONFIG.load(storage)?.gov_account;
    for (depositor, amount) in page {
        DEPOSITS.remove(storage, (proposal_id, &depositor));
        if burn {
            response = response.add_messages(amount.into_iter().map(|coin| {
                HostMsg::Burn {
                    denom: coin.denom,
                    amount: coin.amount,
                    from: gov_account.to_string(),
                }
            }));
        } else if !amount.is_empty() {
            response = response.add_message(HostMsg::SendFromModule {
                to: depositor.into(),
                amount,
            });
        }
    }
    if !last_page {
        return Ok(response);
    }

    Ok(match outcome {
        Outcome::Passed => {
            CLOSING.save(
                storage,
                &Closing {
                    proposal_id,
                    phase: Phase::Execute,
                },
            )?;
            response
        }
        Outcome::Rejected => response.add_event(finish_vote(
            storage,
            proposal_id,
            ProposalStatus::Rejected,
        )?),
        Outcome::Dropped => {
            let proposal = PROPOSALS.load(storage, proposal_id)?;
            INACTIVE_QUEUE.remove(
                storage,
                (proposal.deposit_end_time.nanos(), proposal_id),
            );
            PROPOSALS.remove(storage, proposal_id);
            delete_messages(storage, proposal_id);
            CLOSING.remove(storage);
            response.add_event(result_event(
                "inactive_proposal",
                proposal_id,
                "proposal_dropped",
            ))
        }
    })
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn reply(deps: DepsMut, _env: Env, reply: Reply) -> ContractResult {
    if reply.id != EXECUTE_REPLY_ID {
        return Err(ContractError::UnknownReply(reply.id));
    }
    let proposal_id = CLOSING.load(deps.storage)?.proposal_id;
    let status = if reply.result.is_ok() {
        ProposalStatus::Passed
    } else {
        ProposalStatus::Failed
    };
    Ok(Response::new().add_event(finish_vote(
        deps.storage,
        proposal_id,
        status,
    )?))
}

/// Records the final status of a proposal that reached its voting period.
fn finish_vote(
    storage: &mut dyn Storage,
    proposal_id: u64,
    status: ProposalStatus,
) -> StdResult<Event> {
    let mut proposal = PROPOSALS.load(storage, proposal_id)?;
    let end = proposal
        .voting_end_time
        .ok_or_else(|| StdError::not_found("voting end time"))?;
    proposal.status = status;
    PROPOSALS.save(storage, proposal_id, &proposal)?;
    ACTIVE_QUEUE.remove(storage, (end.nanos(), proposal_id));
    CLOSING.remove(storage);
    let result = match status {
        ProposalStatus::Passed => "proposal_passed",
        ProposalStatus::Failed => "proposal_failed",
        _ => "proposal_rejected",
    };
    Ok(result_event("active_proposal", proposal_id, result))
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(deps: Deps, env: Env, msg: QueryMsg) -> StdResult<Binary> {
    let storage = deps.storage;
    let page_size =
        |limit: Option<u32>| limit.unwrap_or(DEFAULT_LIMIT).min(MAX_LIMIT);
    match msg {
        QueryMsg::Params {} => to_json_binary(&PARAMS.load(storage)?),
        QueryMsg::Proposal { proposal_id } => to_json_binary(&with_messages(
            storage,
            PROPOSALS.load(storage, proposal_id)?,
        )?),
        QueryMsg::Proposals {
            status,
            voter,
            depositor,
            start_after,
            limit,
            reverse,
        } => {
            let validate = |addr: Option<String>| {
                addr.map(|addr| deps.api.addr_validate(&addr)).transpose()
            };
            to_json_binary(&query_proposals(
                storage,
                status,
                validate(voter)?,
                validate(depositor)?,
                start_after,
                page_size(limit) as usize,
                reverse.unwrap_or(false),
            )?)
        }
        QueryMsg::Vote { proposal_id, voter } => {
            let addr = deps.api.addr_validate(&voter)?;
            let Vote { options, metadata } =
                VOTES.load(storage, (proposal_id, &addr))?;
            to_json_binary(&VoteResponse {
                voter,
                options,
                metadata,
            })
        }
        QueryMsg::Votes {
            proposal_id,
            start_after,
            limit,
        } => {
            let after = start_after.map(Addr::unchecked);
            let votes = VOTES
                .prefix(proposal_id)
                .range(
                    storage,
                    after.as_ref().map(Bound::exclusive),
                    None,
                    Order::Ascending,
                )
                .take(page_size(limit) as usize)
                .map(|item| {
                    let (voter, Vote { options, metadata }) = item?;
                    Ok(VoteResponse {
                        voter: voter.into(),
                        options,
                        metadata,
                    })
                })
                .collect::<StdResult<Vec<_>>>()?;
            to_json_binary(&votes)
        }
        QueryMsg::Deposit {
            proposal_id,
            depositor,
        } => {
            let addr = deps.api.addr_validate(&depositor)?;
            to_json_binary(&DepositResponse {
                depositor,
                amount: DEPOSITS.load(storage, (proposal_id, &addr))?,
            })
        }
        QueryMsg::Deposits {
            proposal_id,
            start_after,
            limit,
        } => {
            let after = start_after.map(Addr::unchecked);
            let deposits = DEPOSITS
                .prefix(proposal_id)
                .range(
                    storage,
                    after.as_ref().map(Bound::exclusive),
                    None,
                    Order::Ascending,
                )
                .take(page_size(limit) as usize)
                .map(|item| {
                    let (depositor, amount) = item?;
                    Ok(DepositResponse {
                        depositor: depositor.into(),
                        amount,
                    })
                })
                .collect::<StdResult<Vec<_>>>()?;
            to_json_binary(&deposits)
        }
        QueryMsg::TallyResult { proposal_id } => {
            let proposal = PROPOSALS.load(storage, proposal_id)?;
            to_json_binary(&if proposal.status == ProposalStatus::VotingPeriod {
                tally::current(deps, &env, proposal_id)?
            } else {
                proposal.final_tally_result
            })
        }
    }
}

fn query_proposals(
    storage: &dyn Storage,
    status: Option<ProposalStatus>,
    voter: Option<Addr>,
    depositor: Option<Addr>,
    start_after: Option<u64>,
    limit: usize,
    reverse: bool,
) -> StdResult<ProposalsResponse> {
    let after = start_after.map(Bound::exclusive);
    let range = if reverse {
        PROPOSALS.range(storage, None, after, Order::Descending)
    } else {
        PROPOSALS.range(storage, after, None, Order::Ascending)
    };
    let mut proposals = vec![];
    for (scanned, item) in range.enumerate() {
        let (id, proposal) = item?;
        let matches = status.is_none_or(|status| proposal.status == status)
            && voter
                .as_ref()
                .is_none_or(|addr| VOTES.has(storage, (id, addr)))
            && depositor
                .as_ref()
                .is_none_or(|addr| DEPOSITS.has(storage, (id, addr)));
        if matches && limit > 0 {
            proposals.push(with_messages(storage, proposal)?);
        }
        if proposals.len() >= limit || scanned + 1 == MAX_SCAN {
            return Ok(ProposalsResponse {
                proposals,
                next: Some(id),
            });
        }
    }
    Ok(ProposalsResponse {
        proposals,
        next: None,
    })
}

fn with_messages(
    storage: &dyn Storage,
    proposal: Proposal,
) -> StdResult<ProposalResponse> {
    let messages = load_messages(storage, proposal.id)?;
    Ok(ProposalResponse { proposal, messages })
}

/// Whether the end blocker has started on this proposal. Votes and deposits
/// that arrive then would miss the pages already handled.
fn is_closing(storage: &dyn Storage, proposal_id: u64) -> StdResult<bool> {
    let closing = CLOSING.may_load(storage)?;
    Ok(closing.is_some_and(|closing| closing.proposal_id == proposal_id))
}

fn check_length(config: &Config, text: &str) -> Result<(), ContractError> {
    if text.len() > config.max_metadata_len as usize {
        return Err(ContractError::MetadataTooLong(text.len()));
    }
    Ok(())
}

fn check_vote_options(
    options: &[WeightedVoteOption],
) -> Result<(), ContractError> {
    let invalid = |what: &str| ContractError::InvalidVote(what.to_owned());
    let mut total = Decimal256::zero();
    for (index, vote) in options.iter().enumerate() {
        let weight = Decimal256::from_str(&vote.weight)
            .map_err(|_| invalid("invalid weight"))?;
        if weight.is_zero() || weight > Decimal256::one() {
            return Err(invalid("invalid weight"));
        }
        if options[..index].iter().any(|v| v.option == vote.option) {
            return Err(invalid("duplicated vote option"));
        }
        total += weight;
    }
    if total != Decimal256::one() {
        return Err(invalid("total weight must be 1"));
    }
    Ok(())
}

/// The text the SDK puts in its `proposal_vote` event.
fn format_vote_options(options: &[WeightedVoteOption]) -> String {
    let lines: Vec<String> = options
        .iter()
        .map(|vote| {
            let option = match vote.option {
                VoteOption::Yes => "YES",
                VoteOption::Abstain => "ABSTAIN",
                VoteOption::No => "NO",
                VoteOption::NoWithVeto => "NO_WITH_VETO",
            };
            format!("option:VOTE_OPTION_{option} weight:\"{}\"", vote.weight)
        })
        .collect();
    lines.join(" \n")
}

fn add_coins(coins: Vec<Coin>, more: &[Coin]) -> StdResult<Vec<Coin>> {
    let mut sum = Coins::try_from(coins)
        .map_err(|err| StdError::generic_err(err.to_string()))?;
    for coin in more {
        sum.add(coin.clone())?;
    }
    Ok(sum.into_vec())
}

fn voting_started_event(kind: &str, proposal_id: u64) -> Event {
    Event::new(kind)
        .add_attribute("voting_period_start", proposal_id.to_string())
}

fn result_event(kind: &str, proposal_id: u64, result: &str) -> Event {
    Event::new(kind)
        .add_attribute("proposal_id", proposal_id.to_string())
        .add_attribute("proposal_result", result)
}

fn reject_funds(info: &MessageInfo) -> Result<(), ContractError> {
    if info.funds.is_empty() {
        Ok(())
    } else {
        Err(ContractError::UnexpectedFunds)
    }
}
