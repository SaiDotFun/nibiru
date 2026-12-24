use nibiru_std::cw::Addr;
use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw_state::{Item, Map};

use crate::msg::{ProposalResponse, ProposalStatus, UpgradeMsg};

pub const VOTERS: Item<[Addr; 3]> = Item::new("voters");
pub const LAST_PROPOSAL_ID: Item<u64> = Item::new("last_proposal_id");
pub const PROPOSALS: Map<u64, Proposal> = Map::new("proposals");
pub const MESSAGES: Map<u64, Vec<UpgradeMsg>> = Map::new("messages");
pub const PENDING_DISPATCH: Item<PendingDispatch> =
    Item::new("pending_dispatch_v1");

#[cw_serde]
pub struct Proposal {
    pub deadline: u64,
    pub votes: [Option<bool>; 3],
    pub executing: bool,
}

impl Proposal {
    pub fn response(&self, proposal_id: u64) -> ProposalResponse {
        ProposalResponse {
            proposal_id,
            yes_count: self
                .votes
                .iter()
                .filter(|vote| **vote == Some(true))
                .count() as u8,
            no_count: self
                .votes
                .iter()
                .filter(|vote| **vote == Some(false))
                .count() as u8,
            status: if self.executing {
                ProposalStatus::Executing
            } else {
                ProposalStatus::Open
            },
        }
    }
}

#[cw_serde]
pub struct PendingDispatch {
    pub proposal_id: u64,
    pub msgs: Vec<UpgradeMsg>,
}

// Go reads this key directly, so it cannot use the length-prefixed Map encoding.
pub fn finalized_proposal_key(proposal_id: u64) -> String {
    format!("finalized_proposal_v1/{proposal_id}")
}
