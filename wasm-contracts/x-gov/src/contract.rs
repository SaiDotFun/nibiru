use nibiru_std::cw::{
    to_json_binary, Addr, Binary, Coin, Coins, Decimal256, Deps, DepsMut, Empty,
    Env, MessageInfo, Order, Reply, Response, StdError, StdResult, Storage,
    SubMsg, Timestamp,
};
use nibiru_std::cw_state::Bound;

use crate::{
    error::ContractError,
    msg::{
        DepositResponse, ExecuteMsg, HostMsg, InstantiateMsg, Proposal,
        ProposalResponse, ProposalStatus, ProposalsResponse, QueryMsg,
        TallyResult, VoteOption, VoteResponse, WeightedVoteOption,
    },
    params::{format_coins, valid_coins},
    state::{
        delete_messages, first_due, load_messages, save_messages, Closing,
        Outcome, Phase, Vote, ACTIVE_QUEUE, ADAPTER, CLOSING, DEPOSITS,
        GOV_ACCOUNT, INACTIVE_QUEUE, NEXT_PROPOSAL_ID, PARAMS, PROPOSALS,
        STAKING, VOTES,
    },
    tally::{self, TallyOutcome},
};

/// The SDK's default limit for metadata, title and summary, in bytes.
const MAX_METADATA_LEN: usize = 255;
/// Gas that the messages of one passed proposal may use together. Without its
/// own limit a proposal could exhaust the whole end block call, and then it
/// could never be marked as failed.
pub(crate) const EXECUTION_GAS_LIMIT: u64 = 500_000_000;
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
    for (item, address) in [
        (ADAPTER, msg.adapter),
        (GOV_ACCOUNT, msg.gov_account),
        (STAKING, msg.staking),
    ] {
        item.save(deps.storage, &deps.api.addr_validate(&address)?)?;
    }
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> ContractResult {
    reject_funds(&info)?;
    let sender = info.sender;
    let now = env.block.time;
    match msg {
        ExecuteMsg::SubmitProposal {
            messages,
            initial_deposit,
            metadata,
            title,
            summary,
        } => {
            if messages.is_empty() && metadata.is_empty() {
                return Err(ContractError::NoProposalMsgs);
            }
            let id = create_proposal(
                deps.storage,
                now,
                &sender,
                &initial_deposit,
                [metadata, title, summary],
            )?;
            let urls = messages
                .iter()
                .map(|msg| format!(",{}", msg.type_url))
                .collect();
            save_messages(deps.storage, id, messages);
            let response = Response::new()
                .add_message(HostMsg::CheckProposal { proposal_id: id })
                .add_message(event(
                    "submit_proposal",
                    [
                        ("proposal_id", id.to_string()),
                        ("proposal_messages", urls),
                    ],
                ));
            add_deposit(
                deps.storage,
                now,
                id,
                sender,
                initial_deposit,
                "submit_proposal",
                response,
            )
        }
        ExecuteMsg::Deposit {
            proposal_id,
            amount,
        } => add_deposit(
            deps.storage,
            now,
            proposal_id,
            sender,
            amount,
            "proposal_deposit",
            Response::new(),
        ),
        ExecuteMsg::Vote {
            proposal_id,
            options,
            metadata,
        } => vote(deps.storage, sender, proposal_id, options, metadata),
        ExecuteMsg::UpdateParams { params } => {
            if sender != GOV_ACCOUNT.load(deps.storage)? {
                return Err(ContractError::InvalidSigner(sender.into()));
            }
            params.validate()?;
            PARAMS.save(deps.storage, &params)?;
            Ok(Response::new())
        }
        ExecuteMsg::EndBlock {} | ExecuteMsg::FailClosing {} => {
            if sender != ADAPTER.load(deps.storage)? {
                return Err(ContractError::NotAdapter);
            }
            if matches!(msg, ExecuteMsg::FailClosing {}) {
                return fail_closing(deps.storage, now.nanos());
            }
            end_block(deps, env, tally::step)
        }
    }
}

/// Stores a proposal in its deposit period and returns its ID.
fn create_proposal(
    storage: &mut dyn Storage,
    now: Timestamp,
    proposer: &Addr,
    initial_deposit: &[Coin],
    [metadata, title, summary]: [String; 3],
) -> Result<u64, ContractError> {
    if title.is_empty() {
        return Err(ContractError::EmptyField("title"));
    }
    if summary.is_empty() {
        return Err(ContractError::EmptyField("summary"));
    }
    let params = PARAMS.load(storage)?;
    params.check_initial_deposit(initial_deposit)?;
    for text in [&metadata, &summary, &title] {
        check_length(text)?;
    }

    let id = NEXT_PROPOSAL_ID.load(storage)?;
    NEXT_PROPOSAL_ID.save(storage, &(id + 1))?;
    let deposit_end_time = now.plus_nanos(params.max_deposit_period_nanos.u64());
    let proposal = Proposal {
        id,
        status: ProposalStatus::DepositPeriod,
        final_tally_result: TallyResult::default(),
        submit_time: now,
        deposit_end_time,
        total_deposit: vec![],
        voting_start_time: None,
        voting_end_time: None,
        metadata,
        title,
        summary,
        proposer: proposer.to_string(),
    };
    PROPOSALS.save(storage, id, &proposal)?;
    INACTIVE_QUEUE.save(storage, (deposit_end_time.nanos(), id), &Empty {})?;
    Ok(id)
}

/// Records a deposit and moves it to the gov account. Starts the voting period
/// once the total reaches the minimum, and reports that with `start_event`.
fn add_deposit(
    storage: &mut dyn Storage,
    now: Timestamp,
    proposal_id: u64,
    depositor: Addr,
    amount: Vec<Coin>,
    start_event: &str,
    mut response: Response<HostMsg>,
) -> ContractResult {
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
    params.check_deposit_denoms(&amount)?;
    if !valid_coins(&amount) {
        return Err(ContractError::InvalidCoins(format_coins(&amount)));
    }

    proposal.total_deposit = add_coins(proposal.total_deposit, &amount)?;
    let voting_started = proposal.status == ProposalStatus::DepositPeriod
        && params.min_deposit_reached(&proposal.total_deposit);
    if voting_started {
        let end = now.plus_nanos(params.voting_period_nanos.u64());
        proposal.status = ProposalStatus::VotingPeriod;
        proposal.voting_start_time = Some(now);
        proposal.voting_end_time = Some(end);
        INACTIVE_QUEUE
            .remove(storage, (proposal.deposit_end_time.nanos(), proposal_id));
        ACTIVE_QUEUE.save(storage, (end.nanos(), proposal_id), &Empty {})?;
    }
    PROPOSALS.save(storage, proposal_id, &proposal)?;

    let key = (proposal_id, &depositor);
    let earlier = DEPOSITS.may_load(storage, key)?.unwrap_or_default();
    DEPOSITS.save(storage, key, &add_coins(earlier, &amount)?)?;

    let amount_text = format_coins(&amount);
    // An empty deposit is valid. The bank emits its events as for any other.
    response = response.add_message(HostMsg::SendFromCaller {
        from: depositor.into(),
        to: GOV_ACCOUNT.load(storage)?.into(),
        amount,
    });
    let id = proposal_id.to_string();
    response = response.add_message(event(
        "proposal_deposit",
        [("amount", amount_text), ("proposal_id", id.clone())],
    ));
    if voting_started {
        response = response
            .add_message(event(start_event, [("voting_period_start", id)]));
    }
    Ok(response)
}

fn vote(
    storage: &mut dyn Storage,
    voter: Addr,
    proposal_id: u64,
    options: Vec<WeightedVoteOption>,
    metadata: String,
) -> ContractResult {
    let in_voting_period = PROPOSALS
        .may_load(storage, proposal_id)?
        .is_some_and(|p| p.status == ProposalStatus::VotingPeriod);
    if !in_voting_period || is_closing(storage, proposal_id)? {
        return Err(ContractError::InactiveProposal(proposal_id));
    }
    check_length(&metadata)?;
    check_vote_options(&options)?;

    let voted = event(
        "proposal_vote",
        [
            ("voter", voter.to_string()),
            ("option", format_vote_options(&options)),
            ("proposal_id", proposal_id.to_string()),
        ],
    );
    VOTES.save(storage, (proposal_id, &voter), &Vote { options, metadata })?;
    Ok(Response::new().add_message(voted))
}

fn next_closing(storage: &dyn Storage, now: u64) -> StdResult<Option<Closing>> {
    let closing = if let Some(closing) = CLOSING.may_load(storage)? {
        closing
    } else if let Some(proposal_id) = first_due(storage, &INACTIVE_QUEUE, now)? {
        let burn = PARAMS.load(storage)?.burn_proposal_deposit_prevote;
        Closing {
            proposal_id,
            phase: Phase::Deposits {
                burn,
                outcome: Outcome::Dropped,
            },
        }
    } else if let Some(proposal_id) = first_due(storage, &ACTIVE_QUEUE, now)? {
        Closing {
            proposal_id,
            phase: Phase::Tally,
        }
    } else {
        return Ok(None);
    };
    Ok(Some(closing))
}

// The failed call rolled back, including its first write of CLOSING.
// Select the same proposal without repeating the step that failed.
fn fail_closing(storage: &mut dyn Storage, now: u64) -> ContractResult {
    let closing = next_closing(storage, now)?
        .ok_or_else(|| StdError::not_found("due proposal"))?;
    let id = closing.proposal_id;
    let mut proposal = PROPOSALS.load(storage, id)?;
    let event = match proposal.status {
        ProposalStatus::VotingPeriod => {
            tally::clear(storage, id);
            finish_vote(storage, id, ProposalStatus::Failed)?
        }
        ProposalStatus::DepositPeriod => {
            INACTIVE_QUEUE
                .remove(storage, (proposal.deposit_end_time.nanos(), id));
            proposal.status = ProposalStatus::Failed;
            PROPOSALS.save(storage, id, &proposal)?;
            CLOSING.remove(storage);
            closed_event("inactive_proposal", id, "proposal_failed")
        }
        _ => return Err(ContractError::InactiveProposal(id)),
    };
    Ok(Response::new().add_message(event))
}

/// Moves the earliest expired proposal one phase forward: tally, then
/// deposits, then execution. Proposals below the minimum deposit go first.
pub(crate) fn end_block(
    deps: DepsMut,
    env: Env,
    tally: impl Fn(DepsMut, &Env, u64) -> Result<Option<TallyOutcome>, ContractError>,
) -> ContractResult {
    let now = env.block.time.nanos();
    let storage = deps.storage;
    let Some(closing) = next_closing(storage, now)? else {
        return Ok(Response::new());
    };
    CLOSING.save(storage, &closing)?;

    let proposal_id = closing.proposal_id;
    match closing.phase {
        Phase::Tally => {
            let page = DepsMut {
                storage,
                api: deps.api,
                querier: deps.querier,
            };
            if let Some(outcome) = tally(page, &env, proposal_id)? {
                let mut proposal = PROPOSALS.load(storage, proposal_id)?;
                proposal.final_tally_result = outcome.result;
                PROPOSALS.save(storage, proposal_id, &proposal)?;
                let phase = Phase::Deposits {
                    burn: outcome.burn_deposits,
                    outcome: if outcome.passes {
                        Outcome::Passed
                    } else {
                        Outcome::Rejected
                    },
                };
                CLOSING.save(storage, &Closing { proposal_id, phase })?;
            }
            Ok(Response::new())
        }
        Phase::Deposits { burn, outcome } => {
            settle_deposits(storage, proposal_id, burn, outcome)
        }
        Phase::Execute => Ok(Response::new().add_submessage(
            SubMsg::reply_always(
                HostMsg::ExecuteProposal { proposal_id },
                EXECUTE_REPLY_ID,
            )
            .with_gas_limit(EXECUTION_GAS_LIMIT),
        )),
    }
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
    for (depositor, amount) in page {
        DEPOSITS.remove(storage, (proposal_id, &depositor));
        response = response.add_message(if burn {
            HostMsg::BurnFromModule { amount }
        } else {
            HostMsg::SendFromModule {
                to: depositor.into(),
                amount,
            }
        });
    }
    if !last_page {
        return Ok(response);
    }

    let closed = match outcome {
        Outcome::Passed => {
            let phase = Phase::Execute;
            CLOSING.save(storage, &Closing { proposal_id, phase })?;
            return Ok(response);
        }
        Outcome::Rejected => {
            finish_vote(storage, proposal_id, ProposalStatus::Rejected)?
        }
        Outcome::Dropped => {
            let proposal = PROPOSALS.load(storage, proposal_id)?;
            INACTIVE_QUEUE.remove(
                storage,
                (proposal.deposit_end_time.nanos(), proposal_id),
            );
            PROPOSALS.remove(storage, proposal_id);
            delete_messages(storage, proposal_id);
            CLOSING.remove(storage);
            closed_event("inactive_proposal", proposal_id, "proposal_dropped")
        }
    };
    Ok(response.add_message(closed))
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
    let closed = finish_vote(deps.storage, proposal_id, status)?;
    Ok(Response::new().add_message(closed))
}

/// Records the final status of a proposal that reached its voting period.
fn finish_vote(
    storage: &mut dyn Storage,
    proposal_id: u64,
    status: ProposalStatus,
) -> StdResult<HostMsg> {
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
    Ok(closed_event("active_proposal", proposal_id, result))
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

fn check_length(text: &str) -> Result<(), ContractError> {
    if text.len() > MAX_METADATA_LEN {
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
        let weight = tally::parse_dec(&vote.weight)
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

fn event<const N: usize>(
    kind: &str,
    attributes: [(&str, String); N],
) -> HostMsg {
    HostMsg::EmitEvent {
        kind: kind.to_owned(),
        attributes: attributes
            .map(|(key, value)| (key.to_owned(), value))
            .to_vec(),
    }
}

fn closed_event(kind: &str, proposal_id: u64, result: &str) -> HostMsg {
    event(
        kind,
        [
            ("proposal_id", proposal_id.to_string()),
            ("proposal_result", result.to_owned()),
        ],
    )
}

fn reject_funds(info: &MessageInfo) -> Result<(), ContractError> {
    if info.funds.is_empty() {
        Ok(())
    } else {
        Err(ContractError::UnexpectedFunds)
    }
}
