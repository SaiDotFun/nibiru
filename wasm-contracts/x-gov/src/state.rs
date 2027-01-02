//! Storage layout. Import code writes these records directly, and the host
//! reads `MESSAGES`, so a change here is a state migration.

use nibiru_std::cw::{Addr, Coin, Empty, Order, StdError, StdResult, Storage};
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Item, Map};
use prost::Message;

use crate::msg::{AnyMsg, Params, Proposal, WeightedVoteOption};

/// The chain's own caller, the only one that may end a block.
pub const ADAPTER: Item<Addr> = Item::new("adapter");
/// The gov module account. It holds all deposits, sends the messages of passed
/// proposals, and may update the parameters.
pub const GOV_ACCOUNT: Item<Addr> = Item::new("gov_account");
/// The staking contract, which the tally queries.
pub const STAKING: Item<Addr> = Item::new("staking");

// Activation writes the parameters, the next ID and all later records.
pub const PARAMS: Item<Params> = Item::new("params");
pub const NEXT_PROPOSAL_ID: Item<u64> = Item::new("next_proposal_id");

/// Proposals without their messages.
pub const PROPOSALS: Map<u64, Proposal> = Map::new("proposals");

/// Messages of a proposal as protobuf bytes, `repeated Any messages = 1`, cut
/// into chunks numbered from zero. These values are raw bytes, not JSON. Use
/// `save_messages` and `load_messages`.
pub const MESSAGES: Map<(u64, u32), Empty> = Map::new("messages");

/// Deposits by proposal and depositor.
pub const DEPOSITS: Map<(u64, &Addr), Vec<Coin>> = Map::new("deposits");

/// Votes by proposal and voter. The tally deletes them.
pub const VOTES: Map<(u64, &Addr), Vote> = Map::new("votes");

/// Proposals in their deposit period, by (deposit end in ns, proposal ID).
pub const INACTIVE_QUEUE: Map<(u64, u64), Empty> = Map::new("inactive_queue");

/// Proposals in their voting period, by (voting end in ns, proposal ID).
pub const ACTIVE_QUEUE: Map<(u64, u64), Empty> = Map::new("active_queue");

/// The proposal that the end blocker is part way through closing.
pub const CLOSING: Item<Closing> = Item::new("closing");

#[cw_serde]
pub struct Vote {
    pub options: Vec<WeightedVoteOption>,
    pub metadata: String,
}

#[cw_serde]
pub struct Closing {
    pub proposal_id: u64,
    pub phase: Phase,
}

#[cw_serde]
pub enum Phase {
    Tally,
    Deposits { burn: bool, outcome: Outcome },
    Execute,
}

#[cw_serde]
pub enum Outcome {
    /// The deposit period ended below the minimum deposit.
    Dropped,
    Rejected,
    Passed,
}

/// The VM limits one storage value to 128 KiB.
const MESSAGE_CHUNK_BYTES: usize = 100 * 1024;

#[derive(Clone, PartialEq, Message)]
struct StoredMessages {
    #[prost(message, repeated, tag = "1")]
    messages: Vec<prost_types::Any>,
}

pub fn save_messages(
    storage: &mut dyn Storage,
    proposal_id: u64,
    messages: Vec<AnyMsg>,
) {
    let bytes = StoredMessages {
        messages: messages
            .into_iter()
            .map(|msg| prost_types::Any {
                type_url: msg.type_url,
                value: msg.value.into(),
            })
            .collect(),
    }
    .encode_to_vec();
    for (index, chunk) in bytes.chunks(MESSAGE_CHUNK_BYTES).enumerate() {
        storage.set(&MESSAGES.key((proposal_id, index as u32)), chunk);
    }
}

pub fn load_messages(
    storage: &dyn Storage,
    proposal_id: u64,
) -> StdResult<Vec<AnyMsg>> {
    let mut bytes = Vec::new();
    for index in 0.. {
        match storage.get(&MESSAGES.key((proposal_id, index))) {
            Some(chunk) => bytes.extend(chunk),
            None => break,
        }
    }
    let stored = StoredMessages::decode(bytes.as_slice())
        .map_err(|err| StdError::generic_err(err.to_string()))?;
    Ok(stored
        .messages
        .into_iter()
        .map(|any| AnyMsg {
            type_url: any.type_url,
            value: any.value.into(),
        })
        .collect())
}

pub fn delete_messages(storage: &mut dyn Storage, proposal_id: u64) {
    for index in 0.. {
        let key = MESSAGES.key((proposal_id, index));
        if storage.get(&key).is_none() {
            break;
        }
        storage.remove(&key);
    }
}

/// The proposal in `queue` that ended first, if its end is not after `now`.
pub fn first_due(
    storage: &dyn Storage,
    queue: &Map<(u64, u64), Empty>,
    now: u64,
) -> StdResult<Option<u64>> {
    let first = queue
        .keys(storage, None, None, Order::Ascending)
        .next()
        .transpose()?;
    Ok(first.filter(|(end, _)| *end <= now).map(|(_, id)| id))
}
