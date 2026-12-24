use nibiru_std::cw::{
    to_json_binary, Binary, CosmosMsg, Deps, DepsMut, Env, MessageInfo, Reply,
    Response, StdResult, Storage, SubMsg,
};
use nibiru_std::cw_state::Item;

use crate::{
    error::ContractError,
    msg::{
        ExecuteMsg, GovMsg, InstantiateMsg, ProposalResponse, ProposalStatus,
        QueryMsg, SudoMsg, UpgradeMsg,
    },
    state::{
        finalized_proposal_key, PendingDispatch, Proposal, LAST_PROPOSAL_ID,
        MESSAGES, PENDING_DISPATCH, PROPOSALS, VOTERS,
    },
};

pub const SOFTWARE_UPGRADE_TYPE_URL: &str =
    "/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade";
const MAX_MESSAGES: usize = 8;
const MAX_MESSAGE_BYTES: usize = 16 * 1024;
// Base64 and JSON framing must fit the VM's 128 KiB storage-value limit.
const MAX_BATCH_BYTES: usize = 80 * 1024;
const DISPATCH_REPLY_ID: u64 = 1;
const DISPATCH_GAS_LIMIT: u64 = 2_000_000;

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn instantiate(
    deps: DepsMut,
    _env: Env,
    _info: MessageInfo,
    msg: InstantiateMsg,
) -> Result<Response<GovMsg>, ContractError> {
    let [first, second, third] = msg.voters;
    let first = deps.api.addr_validate(&first)?;
    let second = deps.api.addr_validate(&second)?;
    let third = deps.api.addr_validate(&third)?;
    if first == second || first == third || second == third {
        return Err(ContractError::DuplicateVoter);
    }
    VOTERS.save(deps.storage, &[first, second, third])?;
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn execute(
    deps: DepsMut,
    env: Env,
    info: MessageInfo,
    msg: ExecuteMsg,
) -> Result<Response<GovMsg>, ContractError> {
    let voter = VOTERS
        .load(deps.storage)?
        .iter()
        .position(|voter| voter == &info.sender)
        .ok_or(ContractError::Unauthorized)?;
    let now = env.block.time.seconds();

    match msg {
        ExecuteMsg::Propose { deadline, msgs } => {
            propose(deps.storage, now, deadline, msgs)
        }
        ExecuteMsg::Vote { proposal_id, yes } => {
            let mut proposal = load_open(deps.storage, proposal_id)?;
            if now >= proposal.deadline {
                return Err(ContractError::VotingClosed);
            }
            if proposal.votes[voter].is_some() {
                return Err(ContractError::DuplicateVote);
            }

            proposal.votes[voter] = Some(yes);
            PROPOSALS.save(deps.storage, proposal_id, &proposal)?;
            Ok(Response::new())
        }
    }
}

fn propose(
    storage: &mut dyn Storage,
    now: u64,
    deadline: u64,
    msgs: Vec<UpgradeMsg>,
) -> Result<Response<GovMsg>, ContractError> {
    if deadline <= now {
        return Err(ContractError::InvalidDeadline);
    }
    if msgs.is_empty() || msgs.len() > MAX_MESSAGES {
        return Err(ContractError::InvalidBatchSize);
    }
    let mut batch_bytes = 0;
    for msg in &msgs {
        if msg.type_url != SOFTWARE_UPGRADE_TYPE_URL {
            return Err(ContractError::UnsupportedMessage);
        }
        if msg.value.len() > MAX_MESSAGE_BYTES {
            return Err(ContractError::MessageTooLarge);
        }
        batch_bytes += msg.value.len();
    }
    if batch_bytes > MAX_BATCH_BYTES {
        return Err(ContractError::BatchTooLarge);
    }

    let proposal_id = LAST_PROPOSAL_ID
        .may_load(storage)?
        .unwrap_or_default()
        .checked_add(1)
        .ok_or(ContractError::ProposalIdOverflow)?;
    PROPOSALS.save(
        storage,
        proposal_id,
        &Proposal {
            deadline,
            votes: [None; 3],
            executing: false,
        },
    )?;
    MESSAGES.save(storage, proposal_id, &msgs)?;
    LAST_PROPOSAL_ID.save(storage, &proposal_id)?;
    Ok(Response::new().add_attribute("proposal_id", proposal_id.to_string()))
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn sudo(
    deps: DepsMut,
    env: Env,
    msg: SudoMsg,
) -> Result<Response<GovMsg>, ContractError> {
    let SudoMsg::Finalize { proposal_id } = msg;
    let mut proposal = load_open(deps.storage, proposal_id)?;
    if env.block.time.seconds() < proposal.deadline {
        return Err(ContractError::VotingOpen);
    }
    let outcome = proposal.response(proposal_id);
    if outcome.yes_count < 2 {
        finalize(deps.storage, outcome, ProposalStatus::Rejected)?;
        return Ok(Response::new());
    }
    if PENDING_DISPATCH.exists(deps.storage) {
        return Err(ContractError::DispatchPending);
    }

    let msgs = MESSAGES.load(deps.storage, proposal_id)?;
    PENDING_DISPATCH
        .save(deps.storage, &PendingDispatch { proposal_id, msgs })?;
    proposal.executing = true;
    PROPOSALS.save(deps.storage, proposal_id, &proposal)?;
    let dispatch = CosmosMsg::Custom(GovMsg::GovExecute { proposal_id });
    Ok(Response::new().add_submessage(
        SubMsg::reply_always(dispatch, DISPATCH_REPLY_ID)
            .with_gas_limit(DISPATCH_GAS_LIMIT),
    ))
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn reply(
    deps: DepsMut,
    _env: Env,
    reply: Reply,
) -> Result<Response<GovMsg>, ContractError> {
    if reply.id != DISPATCH_REPLY_ID {
        return Err(ContractError::UnsupportedReply(reply.id));
    }
    let pending = PENDING_DISPATCH.load(deps.storage)?;
    let proposal = PROPOSALS.load(deps.storage, pending.proposal_id)?;
    if !proposal.executing {
        return Err(ContractError::ProposalNotExecuting);
    }

    let status = if reply.result.is_ok() {
        ProposalStatus::Executed
    } else {
        ProposalStatus::Failed
    };
    finalize(deps.storage, proposal.response(pending.proposal_id), status)?;
    PENDING_DISPATCH.remove(deps.storage);
    Ok(Response::new())
}

#[cfg_attr(not(feature = "library"), nibiru_std::cw::entry_point)]
pub fn query(deps: Deps, _env: Env, msg: QueryMsg) -> StdResult<Binary> {
    let QueryMsg::Proposal { proposal_id } = msg;
    let key = finalized_proposal_key(proposal_id);
    let outcome = Item::<ProposalResponse>::new(&key).may_load(deps.storage)?;
    let outcome = match outcome {
        Some(outcome) => outcome,
        None => PROPOSALS
            .load(deps.storage, proposal_id)?
            .response(proposal_id),
    };
    to_json_binary(&outcome)
}

fn load_open(
    storage: &dyn Storage,
    proposal_id: u64,
) -> Result<Proposal, ContractError> {
    let key = finalized_proposal_key(proposal_id);
    if Item::<ProposalResponse>::new(&key).exists(storage) {
        return Err(ContractError::ProposalClosed);
    }
    let proposal = PROPOSALS.load(storage, proposal_id)?;
    if proposal.executing {
        return Err(ContractError::ProposalClosed);
    }
    Ok(proposal)
}

fn finalize(
    storage: &mut dyn Storage,
    mut outcome: ProposalResponse,
    status: ProposalStatus,
) -> StdResult<()> {
    let proposal_id = outcome.proposal_id;
    outcome.status = status;
    let key = finalized_proposal_key(proposal_id);
    Item::new(&key).save(storage, &outcome)?;
    PROPOSALS.remove(storage, proposal_id);
    MESSAGES.remove(storage, proposal_id);
    Ok(())
}
