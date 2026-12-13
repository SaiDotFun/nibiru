use cosmwasm_std::{
    BlockInfo, DepsMut, Env, Order, Response, StdResult, Storage,
};
use cw3::{Proposal, Status};
use cw3_fixed_multisig::state::{BALLOTS, PROPOSALS, PROPOSAL_COUNT};
use cw_utils::{Expiration, Threshold};

use crate::error::ContractError;
use crate::state::{
    Created, FinalOutcome, ProposalBallot, ProposalBody, ProposalState, CONFIG,
    LEGACY_MIGRATED_AT, LEGACY_REJECT_THRESHOLD, MIGRATION_CURSOR, OPEN_IDS,
    PENDING_REFUNDS, PROPOSAL_BODIES, PROPOSAL_STATES,
};

const MAX_MIGRATION_LIMIT: u32 = 50;

pub(crate) fn load_state(
    storage: &dyn Storage,
    id: u64,
) -> StdResult<ProposalState> {
    if let Some(state) = PROPOSAL_STATES.may_load(storage, id)? {
        return Ok(state);
    }
    legacy_state(storage, id, PROPOSALS.load(storage, id)?)
}

fn legacy_state(
    storage: &dyn Storage,
    id: u64,
    legacy: Proposal,
) -> StdResult<ProposalState> {
    Ok(ProposalState {
        title: legacy.title,
        description: legacy.description,
        proposer: legacy.proposer,
        created: Created {
            height: legacy.start_height,
            time: None,
        },
        expires: legacy.expires,
        votes: legacy.votes,
        ballots: legacy_ballots(storage, id)?,
        message_count: legacy.msgs.len() as u32,
        final_outcome: match legacy.status {
            Status::Executed => Some(FinalOutcome::Executed),
            Status::Rejected => Some(FinalOutcome::Rejected),
            _ => None,
        },
        body_id: id,
        restarted_as: None,
        deposit: legacy.deposit,
        threshold: legacy.threshold,
        total_weight: legacy.total_weight,
    })
}

pub(crate) fn load_body(
    storage: &dyn Storage,
    id: u64,
) -> StdResult<ProposalBody> {
    if let Some(state) = PROPOSAL_STATES.may_load(storage, id)? {
        return PROPOSAL_BODIES.load(storage, state.body_id);
    }
    Ok(ProposalBody {
        msgs: PROPOSALS.load(storage, id)?.msgs,
    })
}

pub(crate) fn load_ballots(
    storage: &dyn Storage,
    id: u64,
) -> StdResult<Vec<ProposalBallot>> {
    if let Some(state) = PROPOSAL_STATES.may_load(storage, id)? {
        return Ok(state.ballots);
    }
    legacy_ballots(storage, id)
}

fn legacy_ballots(
    storage: &dyn Storage,
    id: u64,
) -> StdResult<Vec<ProposalBallot>> {
    BALLOTS
        .prefix(id)
        .range(storage, None, None, Order::Ascending)
        .map(|entry| {
            entry.map(|(voter, ballot)| ProposalBallot {
                voter,
                vote: ballot.vote,
                weight: ballot.weight,
            })
        })
        .collect()
}

pub(crate) fn store_new_proposal(
    storage: &mut dyn Storage,
    id: u64,
    state: &ProposalState,
    body: &ProposalBody,
) -> StdResult<()> {
    PROPOSAL_BODIES.save(storage, id, body)?;
    if MIGRATION_CURSOR.may_load(storage)? == Some(id) {
        MIGRATION_CURSOR.save(storage, &id.saturating_add(1))?;
    }
    persist_state(storage, id, state)
}

pub(crate) fn save_state(
    storage: &mut dyn Storage,
    id: u64,
    state: &ProposalState,
) -> StdResult<()> {
    if let Some(legacy) = PROPOSALS.may_load(storage, id)? {
        PROPOSAL_BODIES.save(
            storage,
            id,
            &ProposalBody { msgs: legacy.msgs },
        )?;
        PROPOSALS.remove(storage, id);
        // A vote may already have added a voter. Removing a missing key is safe.
        for ballot in &state.ballots {
            BALLOTS.remove(storage, (id, &ballot.voter));
        }
    }
    persist_state(storage, id, state)
}

fn persist_state(
    storage: &mut dyn Storage,
    id: u64,
    state: &ProposalState,
) -> StdResult<()> {
    PROPOSAL_STATES.save(storage, id, state)?;
    let mut ids = OPEN_IDS.load(storage)?;
    match (ids.binary_search(&id), state.final_outcome.is_some()) {
        (Ok(index), true) => {
            ids.remove(index);
        }
        (Err(index), false) => ids.insert(index, id),
        _ => return Ok(()),
    }
    OPEN_IDS.save(storage, &ids)
}

pub(crate) fn migrate_proposals(
    deps: DepsMut,
    env: Env,
    limit: u32,
) -> Result<Response, ContractError> {
    if limit == 0 {
        return Err(ContractError::ZeroMigrationLimit {});
    }
    let storage = deps.storage;
    let mut converted = 0;
    let count = PROPOSAL_COUNT.may_load(storage)?.unwrap_or_default();
    let cursor = MIGRATION_CURSOR
        .may_load(storage)?
        .unwrap_or(count.saturating_add(1));
    let end = cursor
        .saturating_add(u64::from(limit.min(MAX_MIGRATION_LIMIT)))
        .min(count.saturating_add(1));
    let cfg = CONFIG.load(storage)?;
    let migrated_at = LEGACY_MIGRATED_AT.may_load(storage)?;
    for id in cursor..end {
        if PROPOSAL_STATES.has(storage, id) {
            continue;
        }
        let mut state = load_state(storage, id)?;
        if state.final_outcome.is_none()
            && state.expires.is_expired(&env.block)
            && state.status(&env.block, cfg.reject_threshold) == Status::Rejected
        {
            state.final_outcome = Some(FinalOutcome::Rejected);
            mark_refund_pending(storage, id, &state)?;
        } else if let Some(block) = &migrated_at {
            if state.final_outcome == Some(FinalOutcome::Rejected)
                && legacy_refund_is_unpaid(&PROPOSALS.load(storage, id)?, block)
            {
                mark_refund_pending(storage, id, &state)?;
            }
        }
        save_state(storage, id, &state)?;
        converted += 1;
    }
    if end > cursor {
        MIGRATION_CURSOR.save(storage, &end)?;
    }
    if end > count {
        LEGACY_REJECT_THRESHOLD.remove(storage);
        LEGACY_MIGRATED_AT.remove(storage);
    }
    Ok(Response::new()
        .add_attribute("action", "migrate_proposals")
        .add_attribute("converted", converted.to_string())
        .add_attribute("migration_cursor", end.to_string()))
}

pub(crate) fn mark_refund_pending(
    storage: &mut dyn Storage,
    id: u64,
    prop: &ProposalState,
) -> StdResult<()> {
    if prop
        .deposit
        .as_ref()
        .is_some_and(|deposit| deposit.refund_failed_proposals)
    {
        PENDING_REFUNDS.save(storage, id, &())?;
    }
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
