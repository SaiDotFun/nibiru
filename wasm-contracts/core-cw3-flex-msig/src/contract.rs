use std::cmp::Ordering;

#[cfg(not(feature = "library"))]
use cosmwasm_std::entry_point;
use cosmwasm_std::{
    to_json_binary, Addr, Binary, BlockInfo, CosmosMsg, Deps, DepsMut, Empty,
    Env, MessageInfo, Order, Response, StdResult,
};

use cw2::set_contract_version;

use cw3::{
    Ballot, Proposal, ProposalListResponse, ProposalResponse, Status, Vote,
    VoteInfo, VoteListResponse, VoteResponse, VoterDetail, VoterListResponse,
    VoterResponse, Votes,
};
use cw3_fixed_multisig::state::{next_id, BALLOTS, PROPOSALS};
use cw4::{Cw4Contract, MemberChangedHookMsg, MemberDiff};
use cw_storage_plus::Bound;
use cw_utils::migrate::ensure_older_version;
use cw_utils::{maybe_addr, Expiration, Threshold, ThresholdResponse};
use nibiru_std::events::{
    EventAttributeKey, EventAttributeValue, EventAttributes,
};

use crate::error::ContractError;
use crate::msg::{ExecuteMsg, InstantiateMsg, MigrateMsg, QueryMsg};
use crate::state::{Config, CONFIG, PENDING_REFUNDS, REJECT_THRESHOLD};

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
        max_voting_period: msg.max_voting_period,
        group_addr,
        executor: msg.executor,
        proposal_deposit,
    };
    CONFIG.save(deps.storage, &cfg)?;
    REJECT_THRESHOLD.save(deps.storage, &reject_threshold)?;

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
    let cfg = CONFIG.load(deps.storage)?;
    let total_weight = cfg.group_addr.total_weight(&deps.querier)?;
    Threshold::AbsoluteCount {
        weight: msg.reject_threshold,
    }
    .validate(total_weight)?;

    if cfg
        .proposal_deposit
        .as_ref()
        .is_some_and(|deposit| deposit.refund_failed_proposals)
    {
        let pending = PROPOSALS
            .range(deps.storage, None, None, Order::Ascending)
            .filter_map(|entry| match entry {
                Ok((id, proposal))
                    if legacy_refund_is_unpaid(&proposal, &env.block) =>
                {
                    Some(Ok(id))
                }
                Ok(_) => None,
                Err(error) => Some(Err(error)),
            })
            .collect::<StdResult<Vec<_>>>()?;
        for id in pending {
            PENDING_REFUNDS.save(deps.storage, id, &())?;
        }
    }

    REJECT_THRESHOLD.save(deps.storage, &msg.reject_threshold)?;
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
    // only members of the multisig can create a proposal
    let cfg = CONFIG.load(deps.storage)?;

    // Check that the native deposit was paid (as needed).
    if let Some(deposit) = cfg.proposal_deposit.as_ref() {
        deposit.check_native_deposit_paid(&info)?;
    }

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

    // Take the cw20 token deposit, if required. We do this before
    // creating the proposal struct below so that we can avoid a clone
    // and move the loaded deposit info into it.
    let take_deposit_msg =
        if let Some(deposit_info) = cfg.proposal_deposit.as_ref() {
            deposit_info
                .get_take_deposit_messages(&info.sender, &env.contract.address)?
        } else {
            vec![]
        };

    // create a proposal
    let mut prop = Proposal {
        title,
        description,
        start_height: env.block.height,
        expires,
        msgs,
        status: Status::Open,
        votes: Votes::yes(vote_power),
        threshold: cfg.threshold,
        total_weight: cfg.group_addr.total_weight(&deps.querier)?,
        proposer: info.sender.clone(),
        deposit: cfg.proposal_deposit,
    };
    let reject_threshold = REJECT_THRESHOLD.load(deps.storage)?;
    prop.update_status(&env.block, Some(reject_threshold));
    let id = next_id(deps.storage)?;
    PROPOSALS.save(deps.storage, id, &prop)?;
    if prop.status == Status::Rejected {
        mark_refund_pending(deps.storage, id, &prop)?;
    }

    // add the first yes vote from voter
    let ballot = Ballot {
        weight: vote_power,
        vote: Vote::Yes,
    };
    BALLOTS.save(deps.storage, (id, &info.sender), &ballot)?;

    Ok(
        proposal_attributes("propose", &info.sender, id, prop.status)?
            .into_response()
            .add_messages(take_deposit_msg),
    )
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

    let mut prop = PROPOSALS.load(deps.storage, proposal_id)?;
    if matches!(prop.status, Status::Executed | Status::Rejected) {
        return Err(ContractError::NotOpen {});
    }
    let reject_threshold = REJECT_THRESHOLD.load(deps.storage)?;
    let status = prop.current_status(&env.block, Some(reject_threshold));
    if prop.expires.is_expired(&env.block) {
        if status != Status::Passed || vote != Vote::No {
            return Err(ContractError::Expired {});
        }
    } else if status == Status::Rejected {
        return Err(ContractError::NotOpen {});
    }

    // Only voting members of the multisig can vote
    // Additional check if weight >= 1
    // use a snapshot of "start of proposal"
    let vote_power = cfg
        .group_addr
        .is_voting_member(&deps.querier, &info.sender, prop.start_height)?
        .ok_or(ContractError::Unauthorized {})?;

    let previous_ballot =
        BALLOTS.may_load(deps.storage, (proposal_id, &info.sender))?;
    if let Some(ballot) = previous_ballot.as_ref() {
        subtract_vote(&mut prop.votes, ballot.vote, ballot.weight);
    }

    let ballot = Ballot {
        weight: vote_power,
        vote,
    };
    BALLOTS.save(deps.storage, (proposal_id, &info.sender), &ballot)?;

    // update vote tally
    prop.votes.add_vote(vote, vote_power);
    prop.update_status(&env.block, Some(reject_threshold));
    PROPOSALS.save(deps.storage, proposal_id, &prop)?;

    let mut attrs =
        proposal_attributes("vote", &info.sender, proposal_id, prop.status)?;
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
    if prop.status == Status::Rejected {
        if prop.votes.no >= reject_threshold {
            set_attribute(&mut attrs, "rejected_by", "no_threshold")?;
        }
        mark_refund_pending(deps.storage, proposal_id, &prop)?;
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
    let mut prop = PROPOSALS.load(deps.storage, proposal_id)?;
    let reject_threshold = REJECT_THRESHOLD.load(deps.storage)?;
    prop.update_status(&env.block, Some(reject_threshold));
    if prop.status != Status::Passed {
        return Err(ContractError::WrongExecuteStatus {});
    }

    let cfg = CONFIG.load(deps.storage)?;
    cfg.authorize(&deps.querier, &info.sender)?;

    // set it to executed
    prop.status = Status::Executed;
    PROPOSALS.save(deps.storage, proposal_id, &prop)?;

    // Unconditionally refund here.
    let mut response =
        proposal_attributes("execute", &info.sender, proposal_id, prop.status)?
            .into_response();
    if let Some(deposit) = prop.deposit {
        response = response
            .add_message(deposit.get_return_deposit_message(&prop.proposer)?);
    }
    Ok(response.add_messages(prop.msgs))
}

pub fn exec_close(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    proposal_id: u64,
) -> Result<Response<Empty>, ContractError> {
    let mut prop = PROPOSALS.load(deps.storage, proposal_id)?;
    if matches!(prop.status, Status::Executed | Status::Rejected) {
        return Err(ContractError::WrongCloseStatus {});
    }
    // Expiry or migration can change the effective status without updating storage.
    let reject_threshold = REJECT_THRESHOLD.load(deps.storage)?;
    if prop.current_status(&env.block, Some(reject_threshold)) == Status::Passed
    {
        return Err(ContractError::WrongCloseStatus {});
    }
    if !prop.expires.is_expired(&env.block) {
        return Err(ContractError::NotExpired {});
    }

    // set it to failed
    prop.status = Status::Rejected;
    PROPOSALS.save(deps.storage, proposal_id, &prop)?;

    let attrs =
        proposal_attributes("close", &info.sender, proposal_id, prop.status)?;
    mark_refund_pending(deps.storage, proposal_id, &prop)?;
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
    let prop = PROPOSALS.load(deps.storage, proposal_id)?;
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
        prop.status,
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

fn legacy_refund_is_unpaid(prop: &Proposal, block: &BlockInfo) -> bool {
    if prop.status != Status::Rejected
        || !prop
            .deposit
            .as_ref()
            .is_some_and(|deposit| deposit.refund_failed_proposals)
    {
        return false;
    }
    // Legacy Close could pay only after expiry, and refused a stored Rejected status.
    if !prop.expires.is_expired(block)
        || matches!(prop.expires, Expiration::AtHeight(height) if height <= prop.start_height)
    {
        return true;
    }
    // A tally that failed before expiry must already have been Rejected before Close.
    if matches!(prop.threshold, Threshold::AbsoluteCount { weight } if weight > prop.total_weight)
        || prop.votes.abstain > prop.total_weight
    {
        return false;
    }
    let mut before_expiry = prop.clone();
    before_expiry.expires = Expiration::Never {};
    before_expiry.status = Status::Open;
    before_expiry.current_status(block, None) == Status::Rejected
}

fn mark_refund_pending(
    storage: &mut dyn cosmwasm_std::Storage,
    proposal_id: u64,
    prop: &Proposal,
) -> StdResult<()> {
    if prop
        .deposit
        .as_ref()
        .is_some_and(|deposit| deposit.refund_failed_proposals)
    {
        PENDING_REFUNDS.save(storage, proposal_id, &())?;
    }
    Ok(())
}

pub fn exec_membership_hook(
    deps: DepsMut,
    _env: Env,
    info: MessageInfo,
    _diffs: Vec<MemberDiff>,
) -> Result<Response<Empty>, ContractError> {
    // This is now a no-op
    // But we leave the authorization check as a demo
    let cfg = CONFIG.load(deps.storage)?;
    if info.sender != cfg.group_addr.0 {
        return Err(ContractError::Unauthorized {});
    }

    Ok(Response::default())
}

#[cfg_attr(not(feature = "library"), entry_point)]
pub fn query(deps: Deps, env: Env, msg: QueryMsg) -> StdResult<Binary> {
    match msg {
        QueryMsg::Threshold {} => to_json_binary(&query_threshold(deps)?),
        QueryMsg::RejectThreshold {} => {
            to_json_binary(&REJECT_THRESHOLD.load(deps.storage)?)
        }
        QueryMsg::Proposal { proposal_id } => {
            to_json_binary(&query_proposal(deps, env, proposal_id)?)
        }
        QueryMsg::Vote { proposal_id, voter } => {
            to_json_binary(&query_vote(deps, proposal_id, voter)?)
        }
        QueryMsg::ListProposals { start_after, limit } => {
            to_json_binary(&list_proposals(deps, env, start_after, limit)?)
        }
        QueryMsg::ReverseProposals {
            start_before,
            limit,
        } => to_json_binary(&reverse_proposals(deps, env, start_before, limit)?),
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
    let prop = PROPOSALS.load(deps.storage, id)?;
    let reject_threshold = REJECT_THRESHOLD.load(deps.storage)?;
    let status = prop.current_status(&env.block, Some(reject_threshold));
    let threshold = prop.threshold.to_response(prop.total_weight);
    Ok(ProposalResponse {
        id,
        title: prop.title,
        description: prop.description,
        msgs: prop.msgs,
        status,
        expires: prop.expires,
        proposer: prop.proposer,
        deposit: prop.deposit,
        threshold,
    })
}

// settings for pagination
const MAX_LIMIT: u32 = 30;
const DEFAULT_LIMIT: u32 = 10;

fn list_proposals(
    deps: Deps,
    env: Env,
    start_after: Option<u64>,
    limit: Option<u32>,
) -> StdResult<ProposalListResponse> {
    let reject_threshold = REJECT_THRESHOLD.load(deps.storage)?;
    let limit = limit.unwrap_or(DEFAULT_LIMIT).min(MAX_LIMIT) as usize;
    let start = start_after.map(Bound::exclusive);
    let proposals = PROPOSALS
        .range(deps.storage, start, None, Order::Ascending)
        .take(limit)
        .map(|p| map_proposal(&env.block, reject_threshold, p))
        .collect::<StdResult<_>>()?;

    Ok(ProposalListResponse { proposals })
}

fn reverse_proposals(
    deps: Deps,
    env: Env,
    start_before: Option<u64>,
    limit: Option<u32>,
) -> StdResult<ProposalListResponse> {
    let reject_threshold = REJECT_THRESHOLD.load(deps.storage)?;
    let limit = limit.unwrap_or(DEFAULT_LIMIT).min(MAX_LIMIT) as usize;
    let end = start_before.map(Bound::exclusive);
    let props: StdResult<Vec<_>> = PROPOSALS
        .range(deps.storage, None, end, Order::Descending)
        .take(limit)
        .map(|p| map_proposal(&env.block, reject_threshold, p))
        .collect();

    Ok(ProposalListResponse { proposals: props? })
}

fn map_proposal(
    block: &BlockInfo,
    reject_threshold: u64,
    item: StdResult<(u64, Proposal)>,
) -> StdResult<ProposalResponse> {
    item.map(|(id, prop)| {
        let status = prop.current_status(block, Some(reject_threshold));
        let threshold = prop.threshold.to_response(prop.total_weight);
        ProposalResponse {
            id,
            title: prop.title,
            description: prop.description,
            msgs: prop.msgs,
            status,
            expires: prop.expires,
            deposit: prop.deposit,
            proposer: prop.proposer,
            threshold,
        }
    })
}

fn query_vote(
    deps: Deps,
    proposal_id: u64,
    voter: String,
) -> StdResult<VoteResponse> {
    let voter_addr = deps.api.addr_validate(&voter)?;
    let prop = BALLOTS.may_load(deps.storage, (proposal_id, &voter_addr))?;
    let vote = prop.map(|b| VoteInfo {
        proposal_id,
        voter,
        vote: b.vote,
        weight: b.weight,
    });
    Ok(VoteResponse { vote })
}

fn list_votes(
    deps: Deps,
    proposal_id: u64,
    start_after: Option<String>,
    limit: Option<u32>,
) -> StdResult<VoteListResponse> {
    let limit = limit.unwrap_or(DEFAULT_LIMIT).min(MAX_LIMIT) as usize;
    let addr = maybe_addr(deps.api, start_after)?;
    let start = addr.as_ref().map(Bound::exclusive);

    let votes = BALLOTS
        .prefix(proposal_id)
        .range(deps.storage, start, None, Order::Ascending)
        .take(limit)
        .map(|item| {
            item.map(|(addr, ballot)| VoteInfo {
                proposal_id,
                voter: addr.into(),
                vote: ballot.vote,
                weight: ballot.weight,
            })
        })
        .collect::<StdResult<_>>()?;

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
