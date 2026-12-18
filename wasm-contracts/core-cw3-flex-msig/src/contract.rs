use std::cmp::Ordering;

#[cfg(not(feature = "library"))]
use nibiru_std::cw::entry_point;
use nibiru_std::cw::{
    to_json_binary, Addr, Binary, BlockInfo, CosmosMsg, Deps, DepsMut, Empty,
    Env, MessageInfo, Order, Response, StdResult,
};

use nibiru_std::cw2::set_contract_version;

use cw3::{
    Vote, VoteInfo, VoteListResponse, VoteResponse, VoterDetail,
    VoterListResponse, VoterResponse, Votes,
};
use cw3_fixed_multisig::state::{next_id, PROPOSAL_COUNT};
use cw4::{Cw4Contract, MemberChangedHookMsg, MemberDiff};
use nibiru_std::cw_utils::migrate::ensure_older_version;
use nibiru_std::cw_utils::{
    maybe_addr, Expiration, Threshold, ThresholdResponse,
};
use nibiru_std::events::{
    EventAttributeKey, EventAttributeValue, EventAttributes,
};

use crate::error::ContractError;
use crate::msg::{
    ConfigUpdate, ExecuteMsg, InstantiateMsg, MigrateMsg, ProposalListResponse,
    ProposalResponse, QueryMsg,
};
use crate::proposal_storage::{
    load_body, load_state, mark_refund_pending, migrate_proposals, save_state,
    store_new_proposal,
};
use crate::state::{
    Config, Created, Executor, FinalOutcome, ProposalBallot, ProposalBody,
    ProposalState, ProposalStatus as Status, CONFIG, LEGACY_MIGRATED_AT,
    MIGRATION_CURSOR, OPEN_IDS, PENDING_REFUNDS,
};

// version info for migration info
pub(crate) const CONTRACT_NAME: &str = "crates.io:cw3-flex-multisig";
pub(crate) const CONTRACT_VERSION: &str = env!("CARGO_PKG_VERSION");

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _env: Env,
    _info: MessageInfo,
    msg: InstantiateMsg,
) -> Result<Response, ContractError> {
    let group_addr =
        Cw4Contract(deps.api.addr_validate(&msg.group_addr).map_err(|_| {
            ContractError::InvalidGroup {
                addr: msg.group_addr.clone(),
            }
        })?);
    let total_weight = group_addr.total_weight(&deps.querier)?;
    msg.threshold.validate(total_weight)?;
    let reject_threshold = match (msg.reject_threshold, &msg.threshold) {
        (Some(weight), _) => weight,
        (None, Threshold::AbsoluteCount { weight }) => *weight,
        (None, _) => return Err(ContractError::MissingRejectThreshold {}),
    };
    Threshold::AbsoluteCount {
        weight: reject_threshold,
    }
    .validate(total_weight)?;

    let proposal_deposit = msg
        .proposal_deposit
        .map(|deposit| deposit.into_checked(deps.as_ref()))
        .transpose()?;

    set_contract_version(deps.storage, CONTRACT_NAME, CONTRACT_VERSION)?;

    let cfg = Config {
        threshold: msg.threshold,
        reject_threshold,
        max_voting_period: msg.max_voting_period,
        group_addr,
        executor: msg.executor,
        proposal_deposit,
    };
    CONFIG.save(deps.storage, &cfg)?;
    OPEN_IDS.save(deps.storage, &vec![])?;

    Ok(Response::default())
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn migrate(
    deps: DepsMut,
    env: Env,
    msg: MigrateMsg,
) -> Result<Response, ContractError> {
    let from_version =
        ensure_older_version(deps.storage, CONTRACT_NAME, CONTRACT_VERSION)?;
    if !matches!(from_version.to_string().as_str(), "1.0.1" | "2.1.0") {
        return Err(ContractError::UnsupportedMigration {
            version: from_version.to_string(),
        });
    }
    let mut cfg = CONFIG.load(deps.storage)?;
    let total_weight = cfg.group_addr.total_weight(&deps.querier)?;
    Threshold::AbsoluteCount {
        weight: msg.reject_threshold,
    }
    .validate(total_weight)?;

    cfg.reject_threshold = msg.reject_threshold;
    CONFIG.save(deps.storage, &cfg)?;
    OPEN_IDS.save(deps.storage, &vec![])?;
    MIGRATION_CURSOR.save(deps.storage, &1)?;
    LEGACY_MIGRATED_AT.save(deps.storage, &env.block)?;
    set_contract_version(deps.storage, CONTRACT_NAME, CONTRACT_VERSION)?;
    let mut attrs = EventAttributes::new();
    set_attribute(&mut attrs, "action", "migrate")?;
    set_attribute(&mut attrs, "from_version", from_version.to_string())?;
    set_attribute(&mut attrs, "to_version", CONTRACT_VERSION)?;
    set_attribute(
        &mut attrs,
        "reject_threshold",
        msg.reject_threshold.to_string(),
    )?;
    Ok(attrs.into_response())
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn execute(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> Result<Response<Empty>, ContractError> {
    match msg {
        ExecuteMsg::Propose {
            title,
            description,
            msgs,
            latest,
        } => exec_propose(deps, env, info, title, description, msgs, latest),
        ExecuteMsg::Vote { proposal_id, vote } => {
            exec_vote(deps, env, info, proposal_id, vote)
        }
        ExecuteMsg::Execute { proposal_id } => {
            exec_execute(deps, env, info, proposal_id)
        }
        ExecuteMsg::Close { proposal_id } => {
            exec_close(deps, env, info, proposal_id)
        }
        ExecuteMsg::ClaimRefund { proposal_id } => {
            exec_claim_refund(deps, info, proposal_id)
        }
        ExecuteMsg::MigrateProposals { limit } => {
            migrate_proposals(deps, env, limit)
        }
        ExecuteMsg::UpdateConfig(update) => {
            update_config(deps, env, info, update)
        }
        ExecuteMsg::Repropose { proposal_id } => {
            repropose(deps, env, info, proposal_id)
        }
        ExecuteMsg::MemberChangedHook(MemberChangedHookMsg { diffs }) => {
            exec_membership_hook(deps, env, info, diffs)
        }
    }
}

pub fn exec_propose(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    title: String,
    description: String,
    msgs: Vec<CosmosMsg>,
    // we ignore earliest
    latest: Option<Expiration>,
) -> Result<Response<Empty>, ContractError> {
    if description.len() > 4096 {
        return Err(ContractError::DescriptionTooLong {});
    }
    let cfg = CONFIG.load(deps.storage)?;

    // Only members of the multisig can create a proposal
    // Non-voting members are special - they are allowed to create a proposal and
    // therefore "vote", but they aren't allowed to vote otherwise.
    // Such vote is also special, because despite having 0 weight it still counts when
    // counting threshold passing
    let vote_power = cfg
        .group_addr
        .is_member(&deps.querier, &info.sender, None)?
        .ok_or(ContractError::Unauthorized {})?;

    // max expires also used as default
    let max_expires = cfg.max_voting_period.after(&env.block);
    let mut expires = latest.unwrap_or(max_expires);
    let comp = expires.partial_cmp(&max_expires);
    if let Some(Ordering::Greater) = comp {
        expires = max_expires;
    } else if comp.is_none() {
        return Err(ContractError::WrongExpiration {});
    }

    let take_deposit_msg = take_proposal_deposit(&cfg, &info, &env)?;
    let relative_total_weight = relative_total_weight(&cfg, deps.as_ref())?;
    let id = next_id(deps.storage)?;
    let mut prop = ProposalState {
        title,
        description,
        proposer: info.sender.clone(),
        created: Created {
            height: env.block.height,
            time: Some(env.block.time),
        },
        expires,
        votes: Votes::yes(vote_power),
        ballots: vec![ProposalBallot {
            voter: info.sender.clone(),
            vote: Vote::Yes,
            weight: vote_power,
        }],
        message_count: msgs.len() as u32,
        final_outcome: None,
        rejected_by_expiry: false,
        body_id: id,
        restarts: None,
        restarted_as: None,
        deposit: cfg.proposal_deposit.clone(),
        relative_total_weight,
    };
    let status =
        record_rejection(deps.storage, id, &mut prop, &env.block, &cfg)?;
    store_new_proposal(deps.storage, id, &prop, Some(&ProposalBody { msgs }))?;

    Ok(proposal_attributes("propose", &info.sender, id, status)?
        .into_response()
        .add_messages(take_deposit_msg))
}

fn relative_total_weight(cfg: &Config, deps: Deps) -> StdResult<Option<u64>> {
    match cfg.threshold {
        Threshold::AbsoluteCount { .. } => Ok(None),
        _ => cfg.group_addr.total_weight(&deps.querier).map(Some),
    }
}

fn take_proposal_deposit(
    cfg: &Config,
    info: &MessageInfo,
    env: &Env,
) -> Result<Vec<CosmosMsg>, ContractError> {
    let Some(deposit) = &cfg.proposal_deposit else {
        return Ok(vec![]);
    };
    deposit.check_native_deposit_paid(info)?;
    Ok(
        deposit
            .get_take_deposit_messages(&info.sender, &env.contract.address)?,
    )
}

fn record_rejection(
    storage: &mut dyn nibiru_std::cw::Storage,
    id: u64,
    state: &mut ProposalState,
    block: &BlockInfo,
    cfg: &Config,
) -> StdResult<Status> {
    let status = state.status(block, cfg);
    if matches!(status, Status::Expired | Status::Rejected) {
        state.rejected_by_expiry = status == Status::Expired;
        state.final_outcome = Some(FinalOutcome::Rejected);
        mark_refund_pending(storage, id, state)?;
        return Ok(Status::Rejected);
    }
    Ok(status)
}

fn repropose(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    proposal_id: u64,
) -> Result<Response, ContractError> {
    let cfg = CONFIG.load(deps.storage)?;
    cfg.group_addr
        .is_member(&deps.querier, &info.sender, None)?
        .ok_or(ContractError::Unauthorized {})?;

    let mut old = load_state(deps.storage, proposal_id)?;
    if let Some(proposal_id) = old.restarted_as {
        return Err(ContractError::AlreadyReproposed { proposal_id });
    }
    let status = old.status(&env.block, &cfg);
    if status != Status::Expired && !old.rejected_by_expiry {
        return Err(ContractError::CannotRepropose {});
    }
    let take_deposit_msg = take_proposal_deposit(&cfg, &info, &env)?;
    let relative_total_weight = relative_total_weight(&cfg, deps.as_ref())?;
    let id = next_id(deps.storage)?;
    let state = ProposalState {
        title: old.title.clone(),
        description: old.description.clone(),
        proposer: info.sender.clone(),
        created: Created {
            height: env.block.height,
            time: Some(env.block.time),
        },
        expires: cfg.max_voting_period.after(&env.block),
        votes: Votes::yes(0),
        ballots: vec![],
        message_count: old.message_count,
        final_outcome: None,
        rejected_by_expiry: false,
        body_id: old.body_id,
        restarts: Some(proposal_id),
        restarted_as: None,
        deposit: cfg.proposal_deposit.clone(),
        relative_total_weight,
    };
    if status == Status::Expired {
        record_rejection(deps.storage, proposal_id, &mut old, &env.block, &cfg)?;
    }
    old.restarted_as = Some(id);
    save_state(deps.storage, proposal_id, &old)?;
    store_new_proposal(deps.storage, id, &state, None)?;
    let attrs =
        proposal_attributes("repropose", &info.sender, id, Status::Open)?;
    Ok(attrs
        .into_response()
        .add_attribute("restarts", proposal_id.to_string())
        .add_messages(take_deposit_msg))
}

pub fn exec_vote(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    proposal_id: u64,
    vote: Vote,
) -> Result<Response<Empty>, ContractError> {
    // only members of the multisig can vote
    let cfg = CONFIG.load(deps.storage)?;

    let mut prop = load_state(deps.storage, proposal_id)?;
    if prop.final_outcome.is_some() {
        return Err(ContractError::NotOpen {});
    }
    let status = prop.status(&env.block, &cfg);
    if prop.expires.is_expired(&env.block) {
        if status != Status::Passed || vote != Vote::No {
            return Err(ContractError::Expired {});
        }
    } else if status == Status::Rejected {
        return Err(ContractError::NotOpen {});
    }

    let vote_power = cfg
        .group_addr
        .is_member(&deps.querier, &info.sender, None)?
        .filter(|weight| *weight > 0)
        .ok_or(ContractError::Unauthorized {})?;

    let ballot = ProposalBallot {
        voter: info.sender.clone(),
        weight: vote_power,
        vote,
    };
    let previous_ballot = match prop
        .ballots
        .binary_search_by(|old| old.voter.cmp(&info.sender))
    {
        Ok(index) => {
            let previous = std::mem::replace(&mut prop.ballots[index], ballot);
            subtract_vote(&mut prop.votes, previous.vote, previous.weight);
            Some(previous)
        }
        Err(index) => {
            prop.ballots.insert(index, ballot);
            None
        }
    };
    // Frozen ballots can outlive their membership. Keep the sum representable
    // even if more than one generation of weighted voters participates.
    prop.votes.total().checked_add(vote_power).ok_or_else(|| {
        nibiru_std::cw::StdError::generic_err("Total ballot weight exceeds u64")
    })?;
    prop.votes.add_vote(vote, vote_power);
    let status = record_rejection(
        deps.storage,
        proposal_id,
        &mut prop,
        &env.block,
        &cfg,
    )?;
    save_state(deps.storage, proposal_id, &prop)?;

    let mut attrs =
        proposal_attributes("vote", &info.sender, proposal_id, status)?;
    set_attribute(&mut attrs, "vote", format!("{vote:?}").to_ascii_lowercase())?;
    if let Some(previous) =
        previous_ballot.filter(|previous| previous.vote != vote)
    {
        set_attribute(
            &mut attrs,
            "previous_vote",
            format!("{:?}", previous.vote).to_ascii_lowercase(),
        )?;
    }
    set_attribute(&mut attrs, "weight", vote_power.to_string())?;
    set_attribute(&mut attrs, "yes_weight", prop.votes.yes.to_string())?;
    set_attribute(&mut attrs, "no_weight", prop.votes.no.to_string())?;
    if status == Status::Rejected && !prop.rejected_by_expiry {
        set_attribute(&mut attrs, "rejected_by", "no_threshold")?;
    }
    Ok(attrs.into_response())
}

/// Subtracts the `vote` weight from `Votes` if the tally is not already at 0.
fn subtract_vote(votes: &mut Votes, vote: Vote, weight: u64) {
    match vote {
        Vote::Yes => votes.yes = votes.yes.saturating_sub(weight),
        Vote::No => votes.no = votes.no.saturating_sub(weight),
        Vote::Abstain => votes.abstain = votes.abstain.saturating_sub(weight),
        Vote::Veto => votes.veto = votes.veto.saturating_sub(weight),
    }
}

pub fn exec_execute(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    proposal_id: u64,
) -> Result<Response, ContractError> {
    let cfg = CONFIG.load(deps.storage)?;
    let mut prop = load_state(deps.storage, proposal_id)?;
    if prop.status(&env.block, &cfg) != Status::Passed {
        return Err(ContractError::WrongExecuteStatus {});
    }
    cfg.authorize(&deps.querier, &info.sender)?;

    let body = load_body(deps.storage, proposal_id)?;
    prop.final_outcome = Some(FinalOutcome::Executed);
    save_state(deps.storage, proposal_id, &prop)?;

    let mut response = proposal_attributes(
        "execute",
        &info.sender,
        proposal_id,
        Status::Executed,
    )?
    .into_response();
    if let Some(deposit) = prop.deposit {
        response = response
            .add_message(deposit.get_return_deposit_message(&prop.proposer)?);
    }
    Ok(response.add_messages(body.msgs))
}

pub fn exec_close(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    proposal_id: u64,
) -> Result<Response<Empty>, ContractError> {
    let cfg = CONFIG.load(deps.storage)?;
    let mut prop = load_state(deps.storage, proposal_id)?;
    if prop.final_outcome.is_some()
        || prop.status(&env.block, &cfg) == Status::Passed
    {
        return Err(ContractError::WrongCloseStatus {});
    }
    if !prop.expires.is_expired(&env.block) {
        return Err(ContractError::NotExpired {});
    }

    record_rejection(deps.storage, proposal_id, &mut prop, &env.block, &cfg)?;
    save_state(deps.storage, proposal_id, &prop)?;
    let attrs = proposal_attributes(
        "close",
        &info.sender,
        proposal_id,
        Status::Rejected,
    )?;
    Ok(attrs.into_response())
}

fn exec_claim_refund(
    deps: DepsMut,
    info: MessageInfo,
    proposal_id: u64,
) -> Result<Response, ContractError> {
    if !PENDING_REFUNDS.has(deps.storage, proposal_id) {
        return Err(ContractError::NoPendingRefund { proposal_id });
    }
    let prop = load_state(deps.storage, proposal_id)?;
    let deposit = prop
        .deposit
        .ok_or(ContractError::NoPendingRefund { proposal_id })?;
    let refund = deposit.get_return_deposit_message(&prop.proposer)?;
    // Removal prevents a duplicate claim. A failed transfer rolls back the claim.
    PENDING_REFUNDS.remove(deps.storage, proposal_id);
    let attrs = proposal_attributes(
        "claim_refund",
        &info.sender,
        proposal_id,
        Status::Rejected,
    )?;
    Ok(attrs.into_response().add_message(refund))
}

fn proposal_attributes(
    action: &str,
    sender: &Addr,
    proposal_id: u64,
    status: Status,
) -> StdResult<EventAttributes> {
    let mut attrs = EventAttributes::new();
    set_attribute(&mut attrs, "action", action)?;
    set_attribute(&mut attrs, "sender", sender.as_str())?;
    set_attribute(&mut attrs, "proposal_id", proposal_id.to_string())?;
    set_attribute(&mut attrs, "status", format!("{status:?}"))?;
    Ok(attrs)
}

fn set_attribute(
    attrs: &mut EventAttributes,
    key: &str,
    value: impl AsRef<str>,
) -> StdResult<()> {
    attrs.set(
        EventAttributeKey::new(key)?,
        EventAttributeValue::new(value)?,
    );
    Ok(())
}

pub fn exec_membership_hook(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    _diffs: Vec<MemberDiff>,
) -> Result<Response<Empty>, ContractError> {
    let cfg = CONFIG.load(deps.storage)?;
    if info.sender != cfg.group_addr.0 {
        return Err(ContractError::Unauthorized {});
    }

    cfg.validate(&deps.querier, &env.block)?;
    Ok(Response::default())
}

fn update_config(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    update: ConfigUpdate,
) -> Result<Response, ContractError> {
    if info.sender != env.contract.address {
        return Err(ContractError::Unauthorized {});
    }
    let mut cfg = CONFIG.load(deps.storage)?;
    if let Some(weight) = update.threshold {
        cfg.threshold = Threshold::AbsoluteCount { weight };
    }
    if let Some(weight) = update.reject_threshold {
        cfg.reject_threshold = weight;
    }
    if let Some(period) = update.max_voting_period {
        cfg.max_voting_period = period;
    }
    if let Some(executor) = update.executor {
        cfg.executor = match executor {
            Some(Executor::Only(addr)) => {
                Some(Executor::Only(deps.api.addr_validate(addr.as_str())?))
            }
            other => other,
        };
    }
    if let Some(deposit) = update.proposal_deposit {
        cfg.proposal_deposit = deposit
            .map(|deposit| deposit.into_checked(deps.as_ref()))
            .transpose()?;
    }
    cfg.validate(&deps.querier, &env.block)?;
    CONFIG.save(deps.storage, &cfg)?;
    Ok(Response::new().add_attribute("action", "update_config"))
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn query(deps: Deps, env: Env, msg: QueryMsg) -> StdResult<Binary> {
    match msg {
        QueryMsg::Threshold {} => to_json_binary(&query_threshold(deps)?),
        QueryMsg::RejectThreshold {} => {
            to_json_binary(&CONFIG.load(deps.storage)?.reject_threshold)
        }
        QueryMsg::Proposal { proposal_id } => {
            to_json_binary(&query_proposal(deps, env, proposal_id)?)
        }
        QueryMsg::ProposalBody { proposal_id } => {
            to_json_binary(&load_body(deps.storage, proposal_id)?)
        }
        QueryMsg::Vote { proposal_id, voter } => {
            to_json_binary(&query_vote(deps, proposal_id, voter)?)
        }
        QueryMsg::ListProposals { start_after, limit } => to_json_binary(
            &list_proposals(deps, env, start_after, limit, Order::Ascending)?,
        ),
        QueryMsg::ReverseProposals {
            start_before,
            limit,
        } => to_json_binary(&list_proposals(
            deps,
            env,
            start_before,
            limit,
            Order::Descending,
        )?),
        QueryMsg::ListVotes {
            proposal_id,
            start_after,
            limit,
        } => to_json_binary(&list_votes(deps, proposal_id, start_after, limit)?),
        QueryMsg::Voter { address } => {
            to_json_binary(&query_voter(deps, address)?)
        }
        QueryMsg::ListVoters { start_after, limit } => {
            to_json_binary(&list_voters(deps, start_after, limit)?)
        }
        QueryMsg::Config {} => to_json_binary(&CONFIG.load(deps.storage)?),
    }
}

fn query_threshold(deps: Deps) -> StdResult<ThresholdResponse> {
    let cfg = CONFIG.load(deps.storage)?;
    let total_weight = cfg.group_addr.total_weight(&deps.querier)?;
    Ok(cfg.threshold.to_response(total_weight))
}

fn query_proposal(deps: Deps, env: Env, id: u64) -> StdResult<ProposalResponse> {
    let cfg = CONFIG.load(deps.storage)?;
    proposal_response(deps, &env.block, id, &cfg)
}

const MAX_PROPOSAL_LIMIT: u32 = 50;
const MAX_VOTE_LIMIT: u32 = 30;
const DEFAULT_LIMIT: u32 = 10;

fn list_proposals(
    deps: Deps,
    env: Env,
    cursor: Option<u64>,
    limit: Option<u32>,
    order: Order,
) -> StdResult<ProposalListResponse> {
    let cfg = CONFIG.load(deps.storage)?;
    let proposal_count =
        PROPOSAL_COUNT.may_load(deps.storage)?.unwrap_or_default();
    let limit = limit.unwrap_or(DEFAULT_LIMIT).min(MAX_PROPOSAL_LIMIT) as usize;
    let ids = match order {
        Order::Ascending => {
            cursor.unwrap_or_default().saturating_add(1)..=proposal_count
        }
        Order::Descending => {
            1..=cursor.map_or(proposal_count, |id| {
                id.saturating_sub(1).min(proposal_count)
            })
        }
    };
    let response = |id| proposal_response(deps, &env.block, id, &cfg);
    let proposals = match order {
        Order::Ascending => {
            ids.take(limit).map(response).collect::<StdResult<_>>()?
        }
        Order::Descending => ids
            .rev()
            .take(limit)
            .map(response)
            .collect::<StdResult<_>>()?,
    };

    Ok(ProposalListResponse {
        proposals,
        proposal_count,
    })
}

fn proposal_response(
    deps: Deps,
    block: &BlockInfo,
    id: u64,
    cfg: &Config,
) -> StdResult<ProposalResponse> {
    let state = load_state(deps.storage, id)?;
    let mut status = state.status(block, cfg);
    // Preserve the historical smart-query result before and after conversion.
    if status == Status::Expired && state.created.time.is_none() {
        status = Status::Rejected;
    }
    Ok(ProposalResponse { id, status, state })
}

fn vote_info(proposal_id: u64, ballot: ProposalBallot) -> VoteInfo {
    VoteInfo {
        proposal_id,
        voter: ballot.voter.into(),
        vote: ballot.vote,
        weight: ballot.weight,
    }
}

fn query_vote(
    deps: Deps,
    proposal_id: u64,
    voter: String,
) -> StdResult<VoteResponse> {
    let voter = deps.api.addr_validate(&voter)?;
    let votes =
        crate::proposal_storage::load_ballots(deps.storage, proposal_id)?;
    Ok(VoteResponse {
        vote: votes
            .into_iter()
            .find(|ballot| ballot.voter == voter)
            .map(|ballot| vote_info(proposal_id, ballot)),
    })
}

fn list_votes(
    deps: Deps,
    proposal_id: u64,
    start_after: Option<String>,
    limit: Option<u32>,
) -> StdResult<VoteListResponse> {
    let start = maybe_addr(deps.api, start_after)?;
    let limit = limit.unwrap_or(DEFAULT_LIMIT).min(MAX_VOTE_LIMIT) as usize;
    let votes =
        crate::proposal_storage::load_ballots(deps.storage, proposal_id)?
            .into_iter()
            .filter(|ballot| {
                start.as_ref().is_none_or(|addr| ballot.voter > *addr)
            })
            .take(limit)
            .map(|ballot| vote_info(proposal_id, ballot))
            .collect();
    Ok(VoteListResponse { votes })
}

fn query_voter(deps: Deps, voter: String) -> StdResult<VoterResponse> {
    let cfg = CONFIG.load(deps.storage)?;
    let voter_addr = deps.api.addr_validate(&voter)?;
    let weight = cfg.group_addr.is_member(&deps.querier, &voter_addr, None)?;

    Ok(VoterResponse { weight })
}

fn list_voters(
    deps: Deps,
    start_after: Option<String>,
    limit: Option<u32>,
) -> StdResult<VoterListResponse> {
    let cfg = CONFIG.load(deps.storage)?;
    let voters = cfg
        .group_addr
        .list_members(&deps.querier, start_after, limit)?
        .into_iter()
        .map(|member| VoterDetail {
            addr: member.addr,
            weight: member.weight,
        })
        .collect();
    Ok(VoterListResponse { voters })
}
